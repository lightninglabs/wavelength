package waved

import (
	"context"
	"errors"
	"fmt"
	"math"
	"slices"
	"time"

	"github.com/btcsuite/btcd/btcec/v2"
	"github.com/btcsuite/btcd/btcutil/v2"
	"github.com/btcsuite/btcd/wire/v2"
	"github.com/lightninglabs/wavelength/arkchannel"
	"github.com/lightninglabs/wavelength/arkchannel/oorbridge"
	"github.com/lightninglabs/wavelength/channelruntime"
	"github.com/lightninglabs/wavelength/lib/arkscript"
	oortx "github.com/lightninglabs/wavelength/lib/tx/oor"
	"github.com/lightninglabs/wavelength/lib/types"
	"github.com/lightninglabs/wavelength/oor"
	"github.com/lightninglabs/wavelength/vtxo"
	"github.com/lightninglabs/wavelength/wallet"
)

// newArkChannelOORController binds live source admission to every daemon-owned
// funding controller. Post-commit reconciliation does not invoke the guard.
func (s *Server) newArkChannelOORController(sink arkchannel.ChannelEventSink) (
	*oorbridge.Controller, error) {

	controller, err := oorbridge.New(s.actorSystem, sink)
	if err != nil {
		return nil, err
	}
	controller.SetPreparedSourceValidator(
		s.validatePreparedChannelSource,
	)

	return controller, nil
}

// lookupArkChannelOOR reconciles one deterministic channel transfer without
// selecting or locking fresh VTXOs. Startup maintenance must use this path.
func (s *Server) lookupArkChannelOOR(ctx context.Context,
	terms arkchannel.Terms, backingFee btcutil.Amount) (
	oorbridge.PreparationLookup, error) {

	controller, err := s.newArkChannelOORController(nil)
	if err != nil {
		return oorbridge.PreparationLookup{}, err
	}

	return controller.LookupChannelPreparation(ctx, terms, backingFee)
}

// prepareArkChannelOOR reserves ordinary wallet VTXOs and prepares the exact
// transfer that creates one channel-policy VTXO. The channel FSM commits or
// aborts the prepared OOR after native lnd funding reaches its durable gate.
//
//nolint:funlen // Reservation cleanup stays paired with funding admission.
func (s *Server) prepareArkChannelOOR(ctx context.Context,
	terms arkchannel.Terms, backingFee btcutil.Amount) (
	arkchannel.VTXOBinding, error) {

	if !s.walletRef.IsSome() {
		return arkchannel.VTXOBinding{}, fmt.Errorf("Ark channel " +
			"wallet actor is not initialized")
	}
	if s.vtxoStore == nil {
		return arkchannel.VTXOBinding{}, fmt.Errorf("Ark channel " +
			"VTXO store is not initialized")
	}
	if backingFee <= 0 || terms.Capacity >
		btcutil.Amount(math.MaxInt64)-backingFee {
		return arkchannel.VTXOBinding{}, fmt.Errorf("invalid Ark " +
			"channel backing amount")
	}
	controller, err := s.newArkChannelOORController(nil)
	if err != nil {
		return arkchannel.VTXOBinding{}, err
	}
	recovered, found, err := controller.LookupPreparedChannel(
		ctx, terms, backingFee,
	)
	if err != nil {
		return arkchannel.VTXOBinding{}, err
	}
	if found {
		return recovered, nil
	}
	operatorTerms, err := s.fetchOperatorTerms(ctx)
	if err != nil {
		return arkchannel.VTXOBinding{}, err
	}
	target := terms.Capacity + backingFee
	selected, err := s.selectArkChannelCoins(
		ctx, target, terms, operatorTerms,
	)
	if err != nil {
		return arkchannel.VTXOBinding{}, fmt.Errorf("select Ark "+
			"channel VTXOs: %w", err)
	}
	walletRef := s.walletRef.UnsafeFromSome()
	result := walletRef.Ask(ctx, &wallet.SelectAndLockVTXOsRequest{
		TargetAmount:    target,
		MinChangeAmount: operatorTerms.MinVTXOAmountFloor(),
		Outpoints:       selected,
	}).Await(ctx)
	response, err := result.Unpack()
	if err != nil {
		return arkchannel.VTXOBinding{}, fmt.Errorf("reserve Ark "+
			"channel VTXOs: %w", err)
	}
	locked, ok := response.(*wallet.SelectAndLockVTXOsResponse)
	if !ok {
		return arkchannel.VTXOBinding{}, fmt.Errorf("unexpected VTXO "+
			"selection response %T", response)
	}
	rpcServer := &RPCServer{server: s}
	fail := func(err error) (arkchannel.VTXOBinding, error) {
		unlockArkChannelSelectedVTXOs(ctx, rpcServer, locked)

		return arkchannel.VTXOBinding{}, err
	}

	outpoints := make([]wire.OutPoint, 0, len(locked.SelectedVTXOs))
	reserveEpochs := make(
		map[wire.OutPoint]uint64, len(locked.SelectedVTXOs),
	)
	for _, selected := range locked.SelectedVTXOs {
		outpoints = append(outpoints, selected.Outpoint)
		reserveEpochs[selected.Outpoint] = selected.ReserveEpoch
	}
	inputs, err := BuildTransferInputs(ctx, s.vtxoStore, outpoints)
	if err != nil {
		return fail(fmt.Errorf("build Ark channel inputs: %w", err))
	}
	// A replayed abort must name this selection's reservation, not release
	// a newer owner that reserved the same outpoint after a failed commit.
	applyReserveEpochs(inputs, reserveEpochs)

	if err := s.validateArkChannelSourceLifetime(
		ctx, terms, inputs,
	); err != nil {
		return fail(err)
	}
	inputTotal, err := sumOORInputAmounts(inputs)
	if err != nil {
		return fail(fmt.Errorf("sum Ark channel inputs: %w", err))
	}
	if inputTotal < target {
		return fail(
			fmt.Errorf("selected Ark channel inputs total "+
				"%d, need %d", inputTotal, target),
		)
	}

	var changeOutput *oortx.RecipientOutput
	change := inputTotal - target
	if change > 0 {
		if change < operatorTerms.MinVTXOAmountFloor() {
			return fail(
				fmt.Errorf("Ark channel change %d is below "+
					"the VTXO floor", change),
			)
		}
		output, err := rpcServer.buildOORChangeRecipient(
			ctx, operatorTerms.PubKey, operatorTerms.VTXOExitDelay,
			change,
		)
		if err != nil {
			return fail(err)
		}
		changeOutput = &output
	}

	prepared, err := controller.PrepareChannel(
		ctx, oorbridge.PrepareRequest{
			Terms: terms,
			CheckpointPolicy: arkscript.CheckpointPolicy{
				OperatorKey: operatorTerms.PubKey,
				CSVDelay:    operatorTerms.VTXOExitDelay,
			},
			Inputs:       inputs,
			BackingFee:   backingFee,
			ChangeOutput: changeOutput,
		},
	)
	if err != nil {
		if errors.Is(err, arkchannel.ErrOORPreparationAmbiguous) {
			lookupCtx, cancel := context.WithTimeout(
				context.WithoutCancel(ctx),
				submittedOORUnlockTimeout,
			)
			lookup, lookupErr :=
				controller.LookupChannelPreparation(
					lookupCtx, terms, backingFee,
				)
			cancel()
			if lookupErr != nil {
				s.reconcileArkChannelPreparation(
					ctx, controller, terms, backingFee,
					locked, outpoints,
				)

				return arkchannel.VTXOBinding{}, errors.Join(
					err, lookupErr,
				)
			}

			switch lookup.Status {
			case oorbridge.PreparationAbsent:
				return fail(err)

			case oorbridge.PreparationPrepared:
				if !sameChannelPreparationInputs(
					lookup.InputOutpoints, outpoints,
				) {

					unlockArkChannelSelectedVTXOs(
						ctx, rpcServer, locked,
					)
				}

				return lookup.Binding, nil

			case oorbridge.PreparationPending:
				s.reconcileArkChannelPreparation(
					ctx, controller, terms, backingFee,
					locked, outpoints,
				)

				return arkchannel.VTXOBinding{}, err

			case oorbridge.PreparationAccepted:
				if len(lookup.InputOutpoints) > 0 &&
					!sameChannelPreparationInputs(
						lookup.InputOutpoints,
						outpoints,
					) {

					unlockArkChannelSelectedVTXOs(
						ctx, rpcServer, locked,
					)
				}

				return arkchannel.VTXOBinding{}, err
			}
		}

		return fail(err)
	}
	if prepared.Existing {
		unlockArkChannelSelectedVTXOs(ctx, rpcServer, locked)
	}

	return prepared.Binding, nil
}

// selectArkChannelCoins picks the wallet's coins for a new channel. The caller
// still has to reserve them. A coin can have arrived since the channel was
// planned, so this checks again that the channel could be recovered from the
// coins and that the operator would accept the close.
func (s *Server) selectArkChannelCoins(ctx context.Context,
	funding btcutil.Amount, channel arkchannel.Terms,
	terms *types.OperatorTerms) ([]wire.OutPoint, error) {

	operatorKey, err := btcec.ParsePubKey(channel.VTXO.ArkOperatorKey[:])
	if err != nil {
		return nil, fmt.Errorf("parse channel operator key: %w", err)
	}
	operator := newOperatorID(operatorKey)

	coins, err := s.channelCoins(ctx, true)
	if err != nil {
		return nil, err
	}
	maxHistory := int64(terms.MaxOORLineageVBytes)
	coins = slices.DeleteFunc(coins, func(coin autoCoin) bool {
		return coin.operator != operator ||
			!leavesRoomToClose([]autoCoin{coin}, maxHistory)
	})
	selected, err := selectChannelCoins(
		coins, funding, terms.MinVTXOAmountFloor(),
	)
	if err != nil {
		return nil, err
	}
	if !leavesRoomToClose(selected, maxHistory) {
		return nil, fmt.Errorf("history of the VTXOs leaves no room " +
			"to close the channel")
	}
	outpoints := make([]wire.OutPoint, 0, len(selected))
	for _, coin := range selected {
		outpoints = append(outpoints, coin.outpoint)
	}

	return outpoints, nil
}

// validateArkChannelSourceLifetime admits only inputs whose earliest batch
// expiry leaves the native runtime's full materialization allowance and safety
// margin, and that recovery accepts under the channel's operator key. Durable
// signing snapshots omit batch expiry, so admission reloads each exact input
// from the VTXO store and reads the current backend tip.
func (s *Server) validateArkChannelSourceLifetime(ctx context.Context,
	terms arkchannel.Terms, inputs []oor.TransferInput) error {

	_, err := s.channelSourceAdmissionHeight(ctx, terms, inputs)

	return err
}

// channelSourceAdmissionHeight uses the same tip for source expiry and the
// projected exit's absolute timelocks.
func (s *Server) channelSourceAdmissionHeight(ctx context.Context,
	terms arkchannel.Terms, inputs []oor.TransferInput) (int32, error) {

	if len(inputs) == 0 {
		return 0, fmt.Errorf("Ark channel source inputs are required")
	}
	if s.vtxoStore == nil {
		return 0, fmt.Errorf("Ark channel source VTXO store is " +
			"required")
	}
	expiry := int32(math.MaxInt32)
	sources := make([]*vtxo.Descriptor, 0, len(inputs))
	for _, input := range inputs {
		if input.VTXO == nil {
			return 0, fmt.Errorf("Ark channel source VTXO is " +
				"required")
		}
		saved, err := s.vtxoStore.GetVTXO(ctx, input.VTXO.Outpoint)
		if err != nil {
			return 0, fmt.Errorf("load Ark channel source %s: %w",
				input.VTXO.Outpoint, err)
		}
		expiry = min(expiry, saved.BatchExpiry)
		sources = append(sources, saved)
	}

	// The recovery export runs only after the coins are spent, and rejects
	// sources under another operator key. Make its check while the coins
	// can still go back to the wallet.
	if _, err := channelruntime.ChannelOperatorKey(
		terms.VTXO.ArkOperatorKey, sources,
	); err != nil {
		return 0, fmt.Errorf("%w: %w", arkchannel.ErrSourceInadmissible,
			err)
	}
	if s.chainBackend == nil {
		return 0, fmt.Errorf("Ark channel source chain backend is " +
			"required")
	}
	height, _, err := s.chainBackend.BestBlock(ctx)
	if err != nil {
		return 0, fmt.Errorf("Ark channel source best block: %w", err)
	}
	if err := arkchannel.ValidateSourceLifetime(
		expiry, height, terms.VTXO.FunderDelay,
	); err != nil {
		return 0, fmt.Errorf("Ark channel source lifetime: %w", err)
	}

	return height, nil
}

// unlockArkChannelSelectedVTXOs releases a losing selection even after the
// request that created it has been canceled.
func unlockArkChannelSelectedVTXOs(ctx context.Context, rpcServer *RPCServer,
	locked *wallet.SelectAndLockVTXOsResponse) {

	unlockCtx, cancel := context.WithTimeout(
		context.WithoutCancel(ctx), submittedOORUnlockTimeout,
	)
	defer cancel()

	rpcServer.unlockSelectedVTXOsBestEffort(unlockCtx, locked)
}

// reconcileArkChannelPreparation owns a canceled caller's selected locks until
// the registry proves either a durable owner or a failed/no-session admission.
func (s *Server) reconcileArkChannelPreparation(ctx context.Context,
	controller *oorbridge.Controller, terms arkchannel.Terms,
	backingFee btcutil.Amount, locked *wallet.SelectAndLockVTXOsResponse,
	selected []wire.OutPoint) {

	rpcServer := &RPCServer{server: s}
	unlockVTXOs := rpcServer.unlockSelectedVTXOsBestEffort
	cleanupCtx, cancel := context.WithTimeout(
		context.WithoutCancel(ctx), submittedOORCleanupTimeout,
	)
	go func() {
		defer cancel()

		ticker := time.NewTicker(50 * time.Millisecond)
		defer ticker.Stop()
		for {
			lookup, err := controller.LookupChannelPreparation(
				cleanupCtx, terms, backingFee,
			)
			if err == nil {
				switch lookup.Status {
				case oorbridge.PreparationAbsent:
					unlockVTXOs(
						cleanupCtx, locked,
					)

					return

				case oorbridge.PreparationPending:
					// The accepted registry request may
					// still create the durable session that
					// owns these locks.

				case oorbridge.PreparationPrepared:
					if !sameChannelPreparationInputs(
						lookup.InputOutpoints, selected,
					) {

						unlockVTXOs(
							cleanupCtx, locked,
						)
					}

					return

				case oorbridge.PreparationAccepted:
					if len(lookup.InputOutpoints) > 0 &&
						!sameChannelPreparationInputs(
							lookup.InputOutpoints,
							selected,
						) {

						unlockVTXOs(
							cleanupCtx, locked,
						)
					}

					return
				}
			}

			select {
			case <-cleanupCtx.Done():
				return

			case <-ticker.C:
			}
		}
	}()
}

// sameChannelPreparationInputs compares selections as sets so an idempotent
// winner with different inputs cannot retain a retry's fresh wallet locks.
func sameChannelPreparationInputs(first, second []wire.OutPoint) bool {
	if len(first) != len(second) {
		return false
	}
	counts := make(map[wire.OutPoint]int, len(first))
	for _, outpoint := range first {
		counts[outpoint]++
	}
	for _, outpoint := range second {
		if counts[outpoint] == 0 {
			return false
		}
		counts[outpoint]--
	}

	return true
}
