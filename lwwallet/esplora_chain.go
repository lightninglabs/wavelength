package lwwallet

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"math"
	"sort"
	"strings"
	"sync"
	"time"

	btcaddr "github.com/btcsuite/btcd/address/v2"
	"github.com/btcsuite/btcd/btcjson"
	"github.com/btcsuite/btcd/btcutil/v2/gcs"
	"github.com/btcsuite/btcd/chainhash/v2"
	"github.com/btcsuite/btcd/txscript/v2"
	"github.com/btcsuite/btcd/wire/v2"
	"github.com/btcsuite/btclog/v2"
	"github.com/btcsuite/btcwallet/chain"
	"github.com/btcsuite/btcwallet/waddrmgr"
	"github.com/btcsuite/btcwallet/wtxmgr"
)

// EsploraChainService implements btcwallet's chain.Interface using the
// Esplora REST API. It is a passive consumer of a shared TipPoller: it
// does not poll Esplora for new blocks itself, but instead subscribes
// to the poller's ordered stream and delivers both scoped chain events
// and the legacy FilteredBlockConnected + BlockConnected pair.
type EsploraChainService struct {
	esplora *EsploraClient

	// tipPoller is the shared tip-event source. The chain service
	// never owns this poller; lifecycle is the caller's
	// responsibility (typically the lwwallet integrated wallet).
	tipPoller *TipPoller

	// log is the structured logger for this chain service instance.
	log btclog.Logger

	// The managed syncer never drains the legacy queue. Bound it until
	// Notifications or Rescan activates lossless legacy delivery.
	notifications chan interface{}
	legacyActive  bool
	legacyPending []any

	// mu serializes watch registration, publication and retirement. Never
	// hold it across Esplora requests or blocking channel operations.
	mu sync.Mutex

	// Legacy watches are independent of each managed wallet's watches.
	esploraWatches
	subs map[*esploraSubscription]struct{}

	// bestBlock caches the current chain tip, updated on each
	// processed TipBlock event.
	bestBlock waddrmgr.BlockStamp

	// runCtx owns the event stream until the chain source is stopped.
	runCtx    context.Context //nolint:containedctx
	runCancel context.CancelFunc

	// requestCtx is a child of runCtx. Manager shutdown can interrupt
	// blocking recovery calls without retiring its chain subscription.
	requestCtx context.Context //nolint:containedctx
	cancelHTTP context.CancelFunc

	// maxGapFillPerTipEvent caps the number of missed heights that a
	// single processTipEvent invocation will walk before yielding
	// back to the handleTipEvents loop. Initialized from
	// defaultMaxGapFillPerTipEvent and overridable via the
	// WithMaxGapFillPerTipEvent functional option (tests use this to
	// exercise the cap branch without revealing 256+ heights).
	maxGapFillPerTipEvent int32

	quit     chan struct{}
	stopOnce sync.Once
	wg       sync.WaitGroup
}

// EsploraChainServiceOption configures an EsploraChainService at
// construction time. Options are applied in order, so a later option
// overrides an earlier one for the same field.
type EsploraChainServiceOption func(*EsploraChainService)

// WithMaxGapFillPerTipEvent overrides the per-TipBlock gap-fill cap.
// Intended for tests that need to exercise the bounded-walk branch
// of fillGap; production callers should leave the default in place.
func WithMaxGapFillPerTipEvent(n int32) EsploraChainServiceOption {
	return func(s *EsploraChainService) {
		s.maxGapFillPerTipEvent = n
	}
}

// NewEsploraChainService creates a new chain.Interface backed by the
// Esplora REST API. The provided TipPoller drives new-block
// detection; the caller is responsible for starting and stopping it.
func NewEsploraChainService(esplora *EsploraClient, tipPoller *TipPoller,
	logger btclog.Logger,
	opts ...EsploraChainServiceOption) *EsploraChainService {

	s := &EsploraChainService{
		esplora:               esplora,
		tipPoller:             tipPoller,
		log:                   logger,
		notifications:         make(chan interface{}, 20),
		esploraWatches:        newEsploraWatches(),
		maxGapFillPerTipEvent: defaultMaxGapFillPerTipEvent,
		quit:                  make(chan struct{}),
	}

	for _, opt := range opts {
		opt(s)
	}

	return s
}

// Start seeds the initial chain tip from the configured TipPoller
// (which the caller must have started already) and spawns the
// goroutine that translates each chain event into btcwallet chain
// notifications. The service subscribes to the unified chain stream
// so reorg and tip updates arrive on a single producer-ordered
// channel; this is what lets chain.BlockDisconnected reliably precede
// the replacement chain.BlockConnected events for the new tip.
func (s *EsploraChainService) Start(ctx context.Context) error {
	// Stop owns the lifecycle of the tip subscription.
	tipHeight, tipHash, tipTime, chainSub, err :=
		s.tipPoller.BestBlockAndSubscribeChain()
	if err != nil {
		return fmt.Errorf("subscribe to tip poller: %w", err)
	}

	s.mu.Lock()
	if s.runCtx != nil {
		s.mu.Unlock()
		chainSub.Cancel()

		return errors.New("Esplora chain service already started")
	}

	runCtx, runCancel := context.WithCancel(ctx)
	s.bestBlock = waddrmgr.BlockStamp{
		Height:    tipHeight,
		Hash:      tipHash,
		Timestamp: tipTime,
	}
	s.runCtx = runCtx
	s.runCancel = runCancel
	s.requestCtx, s.cancelHTTP = context.WithCancel(runCtx)
	s.subs = make(map[*esploraSubscription]struct{})
	s.queueLegacy(chain.ClientConnected{})
	s.mu.Unlock()

	s.wg.Add(1)
	go s.handleChainEvents(runCtx, chainSub)

	s.log.InfoS(runCtx, "Esplora chain service started",
		slog.Int("tip_height", int(tipHeight)),
		slog.String("tip_hash", tipHash.String()),
	)

	return nil
}

// Stop signals the polling goroutine to exit. Stop is idempotent
// and safe to call concurrently from multiple goroutines; a
// sync.Once guards the close so two simultaneous Stop calls cannot
// both reach close(s.quit) and panic on a double close.
func (s *EsploraChainService) Stop() {
	s.stopOnce.Do(func() {
		ctx := s.requestContext()
		s.log.InfoS(
			ctx,
			"Stopping Esplora chain service",
		)

		s.mu.Lock()
		cancel := s.runCancel
		s.mu.Unlock()
		if cancel != nil {
			cancel()
		}

		close(s.quit)
	})
}

// WaitForShutdown blocks until the polling goroutine has exited.
func (s *EsploraChainService) WaitForShutdown() {
	s.wg.Wait()
}

// cancelRequests interrupts chain.Interface HTTP calls before Manager.Stop
// waits for the syncer. The event stream remains on runCtx.
func (s *EsploraChainService) cancelRequests() {
	s.mu.Lock()
	cancel := s.cancelHTTP
	s.mu.Unlock()

	if cancel != nil {
		cancel()
	}
}

// requestContext supplies a shutdown signal to chain.Interface methods
// that do not receive a caller context.
func (s *EsploraChainService) requestContext() context.Context {
	s.mu.Lock()
	defer s.mu.Unlock()

	if s.requestCtx != nil {
		return s.requestCtx
	}
	if s.runCtx != nil {
		return s.runCtx
	}

	return context.Background()
}

// GetBestBlock returns the hash and height of the current best block.
// The shared TipPoller already maintains a consistent (height, hash,
// timestamp) triple under its own mutex, resolved against the height
// it actually observed; reading that snapshot here avoids two live
// HTTP round trips per call (and the original TOCTOU between the two
// independent fetches that this method used to defend against).
func (s *EsploraChainService) GetBestBlock() (*chainhash.Hash, int32, error) {
	height, hash, _ := s.tipPoller.BestBlock()

	return &hash, height, nil
}

// GetBlock returns the full deserialized block for the given hash.
func (s *EsploraChainService) GetBlock(hash *chainhash.Hash) (*wire.MsgBlock,
	error) {

	return s.esplora.GetRawBlock(s.requestContext(), *hash)
}

// GetBlockHash returns the block hash at the given height. The height
// is int64 to match the chain.Interface signature.
func (s *EsploraChainService) GetBlockHash(height int64) (*chainhash.Hash,
	error) {

	if height < 0 || height > math.MaxInt32 {
		return nil, fmt.Errorf("%w: height %d", chain.ErrInvalidParam,
			height)
	}

	hash, err := s.esplora.GetBlockHashByHeight(
		s.requestContext(), int32(height),
	)
	if err != nil {
		return nil, err
	}

	return &hash, nil
}

// GetBlockHeight resolves a history query by hash. GetBlockHeader on the
// Esplora client verifies the response ID before caching the metadata.
func (s *EsploraChainService) GetBlockHeight(hash *chainhash.Hash) (int32,
	error) {

	if hash == nil {
		return 0, fmt.Errorf("%w: nil hash", chain.ErrInvalidParam)
	}

	block, err := s.esplora.GetBlockHeader(s.requestContext(), *hash)
	if err != nil {
		return 0, fmt.Errorf("height for block %s: %w", hash, err)
	}
	if block.Height < 0 {
		return 0, fmt.Errorf("negative height %d for block %s",
			block.Height, hash)
	}

	return block.Height, nil
}

// GetBlockHeader returns the deserialized block header for the given
// hash. This calls the Esplora /block/:hash/header endpoint.
func (s *EsploraChainService) GetBlockHeader(hash *chainhash.Hash) (
	*wire.BlockHeader, error) {

	return s.esplora.GetRawBlockHeader(s.requestContext(), *hash)
}

// GetBlockHashes resolves an inclusive range against the live height index.
// Unlike hash-addressed blocks, these mappings can change during a reorg.
func (s *EsploraChainService) GetBlockHashes(start, end int64) (
	[]chainhash.Hash, error) {

	if start < 0 || end < start || end > math.MaxInt32 {
		return nil, fmt.Errorf("%w: height range %d..%d",
			chain.ErrInvalidParam, start, end)
	}

	var hashes []chainhash.Hash
	for h := start; h <= end; h++ {
		hash, err := s.GetBlockHash(h)
		if err != nil {
			return nil, fmt.Errorf("block hash at %d: %w", h, err)
		}

		hashes = append(hashes, *hash)
	}

	return hashes, nil
}

// GetBlocks returns complete blocks in request order for managed recovery.
func (s *EsploraChainService) GetBlocks(hashes []chainhash.Hash) (
	[]*wire.MsgBlock, error) {

	blocks := make([]*wire.MsgBlock, len(hashes))
	for i := range hashes {
		block, err := s.GetBlock(&hashes[i])
		if err != nil {
			return nil, fmt.Errorf("block %s: %w", hashes[i], err)
		}

		blocks[i] = block
	}

	return blocks, nil
}

// GetBlockHeaders returns verified headers in request order.
func (s *EsploraChainService) GetBlockHeaders(hashes []chainhash.Hash) (
	[]*wire.BlockHeader, error) {

	headers := make([]*wire.BlockHeader, len(hashes))
	for i := range hashes {
		header, err := s.GetBlockHeader(&hashes[i])
		if err != nil {
			return nil, fmt.Errorf("header %s: %w", hashes[i], err)
		}

		headers[i] = header
	}

	return headers, nil
}

// GetCFilter reports that Esplora has no BIP 157 filter endpoint.
func (s *EsploraChainService) GetCFilter(_ *chainhash.Hash, _ wire.FilterType) (
	*gcs.Filter, error) {

	return nil, fmt.Errorf("Esplora compact filters: %w",
		errors.ErrUnsupported)
}

// GetCFilters explicitly signals that the syncer must scan full blocks.
func (s *EsploraChainService) GetCFilters(_ []chainhash.Hash,
	_ wire.FilterType) ([]*gcs.Filter, error) {

	return nil, fmt.Errorf("Esplora compact filters: %w",
		errors.ErrUnsupported)
}

// IsCurrent returns true because the Esplora backend is assumed to
// always be synced with the network.
func (s *EsploraChainService) IsCurrent() bool {
	return true
}

// FilterBlocks reports the first block in the batch containing a
// transaction relevant to the given addresses or watched outpoints.
//
// It answers from the Esplora address index rather than by downloading
// blocks. The block-scanning shape of chain.Interface is a poor fit for
// an indexed backend: btcwallet's recovery loop calls this once per
// matching block while it expands its gap-limit horizon, so a per-block
// implementation costs one full block download per block in the range —
// on a restore-from-seed that is the entire chain since the wallet's
// birthday, twice over (recovery here, then the catch-up rescan).
//
// Nothing in the FilterBlocksRequest/Response contract requires reading
// blocks: the caller asks which of *these* addresses appear in *this*
// range and where the earliest such block is. That is a history lookup
// per address, which is what an index is for. Matching itself still goes
// through filterBlock on the candidate transactions, so the semantics of
// what counts as a match are identical to the scanning path.
func (s *EsploraChainService) FilterBlocks(req *chain.FilterBlocksRequest) (
	*chain.FilterBlocksResponse, error) {

	ctx := s.requestContext()

	if len(req.Blocks) == 0 {
		return nil, nil
	}

	// Index the requested range by height. Results from the address
	// index are clamped to this set: it is the caller's view of the
	// chain, and the live index can report a height the caller has not
	// asked about (or one a reorg has since retracted).
	type blockSlot struct {
		batchIdx uint32
		meta     wtxmgr.BlockMeta
	}
	slots := make(map[int32]blockSlot, len(req.Blocks))
	minHeight := req.Blocks[0].Height
	for i, meta := range req.Blocks {
		slots[meta.Height] = blockSlot{
			batchIdx: uint32(i),
			meta:     meta,
		}
		if meta.Height < minHeight {
			minHeight = meta.Height
		}
	}

	// Build a pkScript lookup table from the address sets so we
	// can efficiently match transaction outputs.
	addrScripts := make(map[string]addressMatch)

	for scopedIdx, addr := range req.ExternalAddrs {
		pkScript, err := txscript.PayToAddrScript(addr)
		if err != nil {
			continue
		}

		addrScripts[string(pkScript)] = addressMatch{
			scope:    scopedIdx.Scope,
			index:    scopedIdx.Index,
			external: true,
		}
	}

	for scopedIdx, addr := range req.InternalAddrs {
		pkScript, err := txscript.PayToAddrScript(addr)
		if err != nil {
			continue
		}

		addrScripts[string(pkScript)] = addressMatch{
			scope:    scopedIdx.Scope,
			index:    scopedIdx.Index,
			external: false,
		}
	}

	// Probe every script the caller cares about. The watched outpoints'
	// addresses are probed too but deliberately kept out of
	// addrScripts: a transaction spending a watched outpoint is
	// relevant even when it pays none of the derived addresses, yet the
	// outpoint's own address must not be reported as a *found* address
	// or it would push the recovery horizon on evidence the caller did
	// not ask about.
	probes := make(map[string]struct{}, len(addrScripts))
	for script := range addrScripts {
		probes[script] = struct{}{}
	}
	for _, addr := range req.WatchedOutPoints {
		pkScript, err := txscript.PayToAddrScript(addr)
		if err != nil {
			return s.fallbackFilterBlocks(
				ctx, req, addrScripts, fmt.Errorf("derive "+
					"watched outpoint script: %w", err),
			)
		}
		probes[string(pkScript)] = struct{}{}
	}

	// Collect candidate txids per requested height. Every indexed block
	// identity is checked against the caller's canonical batch before its
	// transactions are trusted.
	candidates := make(map[int32]map[chainhash.Hash]struct{})
	for script := range probes {
		refs, err := s.scriptHistoryToHeight(
			ctx, []byte(script), minHeight,
		)
		if err != nil {
			return s.fallbackFilterBlocks(
				ctx, req, addrScripts, err,
			)
		}

		for _, ref := range refs {
			if !ref.Status.Confirmed {
				continue
			}

			height, blockHash, err := indexedBlock(ref)
			if err != nil {
				return s.fallbackFilterBlocks(
					ctx, req, addrScripts, err,
				)
			}

			slot, wanted := slots[height]
			if !wanted {
				continue
			}
			if blockHash != slot.meta.Hash {
				err := fmt.Errorf("indexed block mismatch at "+
					"%d: got %s, want %s", height,
					blockHash, slot.meta.Hash)

				return s.fallbackFilterBlocks(
					ctx, req, addrScripts, err,
				)
			}

			txid, err := chainhash.NewHashFromStr(ref.Txid)
			if err != nil {
				err := fmt.Errorf("parse history txid %q: %w",
					ref.Txid, err)

				return s.fallbackFilterBlocks(
					ctx, req, addrScripts, err,
				)
			}

			if candidates[height] == nil {
				candidates[height] = make(
					map[chainhash.Hash]struct{},
				)
			}
			candidates[height][*txid] = struct{}{}
		}
	}

	if len(candidates) == 0 {
		return nil, nil
	}

	// The caller trims its batch past the returned block, so candidates
	// must be tested from lowest to highest. An indexed history entry can
	// still be a false candidate, notably a funding transaction for a
	// watched-outpoint script that does not itself spend the outpoint.
	heights := make([]int32, 0, len(candidates))
	for height := range candidates {
		heights = append(heights, height)
	}
	sort.Slice(heights, func(i, j int) bool {
		return heights[i] < heights[j]
	})

	for _, height := range heights {
		slot := slots[height]
		block := &wire.MsgBlock{}
		for txid := range candidates[height] {
			tx, err := s.esplora.GetRawTx(ctx, txid)
			if err != nil {
				err := fmt.Errorf("get history tx %s: %w", txid,
					err)

				return s.fallbackFilterBlocks(
					ctx, req, addrScripts, err,
				)
			}
			block.Transactions = append(block.Transactions, tx)
		}

		ordered, err := sortTxsByDependency(block.Transactions)
		if err != nil {
			return s.fallbackFilterBlocks(
				ctx, req, addrScripts, err,
			)
		}
		block.Transactions = ordered

		resp := s.filterBlock(
			block, slot.meta, slot.batchIdx, addrScripts,
			req.WatchedOutPoints,
		)
		if resp != nil {
			return resp, nil
		}
	}

	return nil, nil
}

// scriptHistoryToHeight returns the script's confirmed history, paging
// back until it reaches minHeight or runs out.
//
// Esplora returns history newest-first, 25 confirmed entries per page, so
// an address with a long history needs paging to reach an old recovery
// batch. The page budget bounds a pathological address (an exchange hot
// wallet someone pasted a key from) rather than walking forever.
func (s *EsploraChainService) scriptHistoryToHeight(ctx context.Context,
	pkScript []byte, minHeight int32) ([]esploraScriptTx, error) {

	var (
		all      []esploraScriptTx
		lastSeen string
	)

	for range maxScriptTxPages {
		refs, err := s.esplora.GetScriptChainTxs(
			ctx, pkScript, lastSeen,
		)
		if err != nil {
			return nil, fmt.Errorf("get script history: %w", err)
		}
		if len(refs) == 0 {
			return all, nil
		}

		all = append(all, refs...)
		last := refs[len(refs)-1]
		if int32(last.Status.BlockHeight) < minHeight {
			return all, nil
		}
		if last.Txid == lastSeen {
			return nil, fmt.Errorf("script history pagination did "+
				"not advance past %s", lastSeen)
		}

		lastSeen = last.Txid
	}

	return nil, errHistoryTooLong
}

// fallbackFilterBlocks scans the requested blocks when the address index
// cannot safely and completely answer the query.
func (s *EsploraChainService) fallbackFilterBlocks(ctx context.Context,
	req *chain.FilterBlocksRequest, addrScripts map[string]addressMatch,
	indexErr error) (*chain.FilterBlocksResponse, error) {

	if ctx.Err() != nil {
		return nil, indexErr
	}

	s.log.WarnS(ctx, "Address index filter failed; scanning blocks",
		indexErr,
	)

	resp, err := s.filterBlocksFromBlocks(ctx, req, addrScripts)
	if err != nil {
		return nil, fmt.Errorf("address index failed (%v), block "+
			"scan: %w", indexErr, err)
	}

	return resp, nil
}

// filterBlocksFromBlocks implements FilterBlocks by downloading and
// scanning each requested block in order.
func (s *EsploraChainService) filterBlocksFromBlocks(ctx context.Context,
	req *chain.FilterBlocksRequest, addrScripts map[string]addressMatch) (
	*chain.FilterBlocksResponse, error) {

	for batchIdx, blockMeta := range req.Blocks {
		block, err := s.esplora.GetRawBlock(ctx, blockMeta.Hash)
		if err != nil {
			return nil, fmt.Errorf("get block %s: %w",
				blockMeta.Hash, err)
		}

		resp := s.filterBlock(
			block, blockMeta, uint32(batchIdx), addrScripts,
			req.WatchedOutPoints,
		)
		if resp != nil {
			return resp, nil
		}
	}

	return nil, nil
}

// indexedBlock validates and returns one history entry's block identity.
func indexedBlock(ref esploraScriptTx) (int32, chainhash.Hash, error) {
	var none chainhash.Hash

	if !ref.Status.Confirmed {
		return 0, none, fmt.Errorf("history tx %s is unconfirmed",
			ref.Txid)
	}

	height := int32(ref.Status.BlockHeight)
	if int64(height) != ref.Status.BlockHeight || height < 0 {
		return 0, none, fmt.Errorf("history tx %s has invalid "+
			"height %d", ref.Txid, ref.Status.BlockHeight)
	}

	blockHash, err := chainhash.NewHashFromStr(ref.Status.BlockHash)
	if err != nil {
		return 0, none, fmt.Errorf("parse history block hash %q: %w",
			ref.Status.BlockHash, err)
	}

	return height, *blockHash, nil
}

// sortTxsByDependency orders a transaction set so every in-set parent
// precedes its children. Esplora history order and Go map iteration do not
// preserve the block order btcwallet relies on when crediting and spending
// wallet outputs in the same block.
func sortTxsByDependency(txs []*wire.MsgTx) ([]*wire.MsgTx, error) {
	byHash := make(map[chainhash.Hash]*wire.MsgTx, len(txs))
	for _, tx := range txs {
		txHash := tx.TxHash()
		if _, ok := byHash[txHash]; ok {
			return nil, fmt.Errorf("duplicate transaction %s",
				txHash)
		}
		byHash[txHash] = tx
	}

	indegree := make(map[chainhash.Hash]int, len(txs))
	children := make(map[chainhash.Hash][]chainhash.Hash)
	for txHash, tx := range byHash {
		for _, txIn := range tx.TxIn {
			parent := txIn.PreviousOutPoint.Hash
			if _, ok := byHash[parent]; !ok {
				continue
			}

			indegree[txHash]++
			children[parent] = append(children[parent], txHash)
		}
	}

	ready := make([]chainhash.Hash, 0, len(txs))
	for txHash := range byHash {
		if indegree[txHash] == 0 {
			ready = append(ready, txHash)
		}
	}
	sort.Slice(ready, func(i, j int) bool {
		return ready[i].String() < ready[j].String()
	})

	ordered := make([]*wire.MsgTx, 0, len(txs))
	for len(ready) > 0 {
		txHash := ready[0]
		ready = ready[1:]
		ordered = append(ordered, byHash[txHash])

		for _, child := range children[txHash] {
			indegree[child]--
			if indegree[child] == 0 {
				ready = append(ready, child)
			}
		}
		sort.Slice(ready, func(i, j int) bool {
			return ready[i].String() < ready[j].String()
		})
	}

	if len(ordered) != len(txs) {
		return nil, fmt.Errorf("transaction dependency cycle")
	}

	return ordered, nil
}

// addressMatch pairs an address's key scope and index with whether
// it is external or internal. This is used to populate the
// FoundExternalAddrs / FoundInternalAddrs maps in the filter response.
type addressMatch struct {
	scope    waddrmgr.KeyScope
	index    uint32
	external bool
}

// filterBlock checks a single block for transactions matching the
// given address scripts or watched outpoints. Returns nil if no
// matches are found.
func (s *EsploraChainService) filterBlock(
	block *wire.MsgBlock, meta wtxmgr.BlockMeta,
	batchIdx uint32, addrScripts map[string]addressMatch,
	watchedOPs map[wire.OutPoint]btcaddr.Address,
) *chain.FilterBlocksResponse {

	var (
		foundExternal = make(
			map[waddrmgr.KeyScope]map[uint32]struct{},
		)
		foundInternal = make(
			map[waddrmgr.KeyScope]map[uint32]struct{},
		)
		foundOutpoints = make(
			map[wire.OutPoint]btcaddr.Address,
		)
		relevantTxns []*wire.MsgTx
	)

	matched := false

	for _, tx := range block.Transactions {
		txMatched := false

		// Check outputs against watched addresses.
		for _, txOut := range tx.TxOut {
			match, ok := addrScripts[string(txOut.PkScript)]
			if !ok {
				continue
			}

			txMatched = true

			if match.external {
				if foundExternal[match.scope] == nil {
					foundExternal[match.scope] =
						make(map[uint32]struct{})
				}

				foundExternal[match.scope][match.index] =
					struct{}{}
			} else {
				if foundInternal[match.scope] == nil {
					foundInternal[match.scope] =
						make(map[uint32]struct{})
				}

				foundInternal[match.scope][match.index] =
					struct{}{}
			}
		}

		// Check inputs against watched outpoints.
		for _, txIn := range tx.TxIn {
			addr, ok := watchedOPs[txIn.PreviousOutPoint]
			if !ok {
				continue
			}

			txMatched = true
			foundOutpoints[txIn.PreviousOutPoint] = addr
		}

		if txMatched {
			matched = true
			relevantTxns = append(relevantTxns, tx)
		}
	}

	if !matched {
		return nil
	}

	return &chain.FilterBlocksResponse{
		BatchIndex:         batchIdx,
		BlockMeta:          meta,
		FoundExternalAddrs: foundExternal,
		FoundInternalAddrs: foundInternal,
		FoundOutPoints:     foundOutpoints,
		RelevantTxns:       relevantTxns,
	}
}

// BlockStamp returns the cached best block stamp. This is updated by
// the polling loop whenever a new block is detected.
func (s *EsploraChainService) BlockStamp() (*waddrmgr.BlockStamp, error) {
	s.mu.Lock()
	stamp := s.bestBlock
	s.mu.Unlock()

	return &stamp, nil
}

// SendRawTransaction broadcasts a signed transaction to the network
// via the Esplora API. The allowHighFees parameter is ignored since
// Esplora does not support fee-rate validation before broadcast.
func (s *EsploraChainService) SendRawTransaction(tx *wire.MsgTx,
	allowHighFees bool) (*chainhash.Hash, error) {

	ctx := s.requestContext()
	_, err := s.esplora.BroadcastTx(ctx, tx)
	if err != nil {
		return nil, fmt.Errorf("broadcast tx: %w", err)
	}

	txHash := tx.TxHash()

	return &txHash, nil
}

// SubmitPackage is not supported by the Esplora backend. Esplora is a REST
// block-explorer API with no package-relay (submitpackage) endpoint, so
// atomic parent+child submission is unavailable; deployments that need
// v3/TRUC CPFP package relay must use a bitcoind- or lnd-backed chain source.
func (s *EsploraChainService) SubmitPackage(_ []*wire.MsgTx, _ *float64) (
	*btcjson.SubmitPackageResult, error) {

	return nil, fmt.Errorf("SubmitPackage not supported by Esplora chain " +
		"backend")
}

// Rescan walks the chain from the block identified by startHash
// forward to the current tip, checking each block for transactions
// that match the given addresses or outpoints.
//
// Block data is fetched synchronously, but notifications are flushed
// to the notification channel in a background goroutine. This avoids
// a deadlock with btcwallet's handleChainNotifications: during initial
// sync, handleChainNotifications blocks on the rescan result (via
// rescanWithTarget → SubmitRescan), while Rescan tries to send
// FilteredBlockConnected notifications to the same channel that
// handleChainNotifications reads from. If the channel buffer fills,
// both sides block permanently. Sending notifications asynchronously
// lets Rescan return immediately, unblocking handleChainNotifications
// to drain the queued notifications.
func (s *EsploraChainService) Rescan(startHash *chainhash.Hash,
	addrs []btcaddr.Address,
	outpoints map[wire.OutPoint]btcaddr.Address) error {

	ctx := s.requestContext()

	// Keep recovery's evolving outpoints separate from live watches:
	// a rescan can overlap both tip delivery and address registration.
	scan := newEsploraWatches()
	scripts, err := watchScripts(addrs)
	if err != nil {
		return fmt.Errorf("register rescan addresses: %w", err)
	}
	scan.scripts = scripts
	for outpoint := range outpoints {
		scan.watchedOutpoints[outpoint] = struct{}{}
	}

	s.mu.Lock()
	s.legacyActive = true
	s.addWatches(scan)
	s.mu.Unlock()

	// Look up the starting block height.
	startBlock, err := s.esplora.GetBlockHeader(
		ctx, *startHash,
	)
	if err != nil {
		return fmt.Errorf("get start block header: %w", err)
	}

	startHeight := startBlock.Height

	// Get the current chain tip.
	tipHeight, err := s.esplora.GetTipHeight(ctx)
	if err != nil {
		return fmt.Errorf("get tip height for rescan: %w", err)
	}
	if startHeight > tipHeight {
		return fmt.Errorf("rescan start height %d exceeds tip %d",
			startHeight, tipHeight)
	}

	s.log.InfoS(ctx, "Starting chain rescan",
		slog.Int("start_height", int(startHeight)),
		slog.Int("tip_height", int(tipHeight)),
		slog.Int("watched_addrs", len(addrs)),
		slog.Int("watched_outpoints", len(outpoints)),
	)

	// Collect all notifications first, then flush them
	// asynchronously. See method doc for deadlock rationale.
	var (
		pending   []interface{}
		finalHash chainhash.Hash
		finalTime time.Time
	)

	// Ask the address index which transactions in this range are
	// relevant, instead of downloading every block and scanning it.
	// The wallet still needs a notification per height to advance its
	// sync state (waddrmgr's PutSyncedTo requires the previous height's
	// hash to exist, so heights cannot be skipped), but the block
	// *bodies* are what cost real bandwidth on a long rescan — a 4MB
	// block per height versus a handful of history lookups for the
	// whole range.
	relevantByHeight, err := s.rescanRelevantTxs(
		ctx, scan.scripts, outpoints, startHeight, tipHeight,
	)
	if err != nil {
		if ctx.Err() != nil {
			return err
		}

		s.log.WarnS(ctx, "Address index rescan failed; scanning blocks",
			err,
		)
		relevantByHeight = nil
	}

	// Walk each block from start to tip.
	for height := startHeight; height <= tipHeight; height++ {
		blockHash, err := s.esplora.GetBlockHashByHeight(
			ctx, height,
		)
		if err != nil {
			return fmt.Errorf("get block hash at %d: %w", height,
				err)
		}

		blockHeader, err := s.esplora.GetBlockHeader(
			ctx, blockHash,
		)
		if err != nil {
			return fmt.Errorf("get block header at %d: %w", height,
				err)
		}

		blockMeta := wtxmgr.BlockMeta{
			Block: wtxmgr.Block{
				Hash:   blockHash,
				Height: height,
			},
			Time: time.Unix(blockHeader.Timestamp, 0),
		}
		finalHash = blockHash
		finalTime = blockMeta.Time

		// Build records for whatever the index attributed to this
		// canonical block. An inconsistent index answer falls back to
		// the original full-block scan. An empty answer is trusted; see
		// the package invariant documenting the index-completeness
		// boundary.
		var matchedTxs []*wire.MsgTx
		indexed, hasIndexed := relevantByHeight[height]
		scanBlock := relevantByHeight == nil
		if hasIndexed && indexed.blockHash != blockHash {
			s.log.WarnS(ctx, "Indexed rescan block mismatch; "+
				"scanning block", fmt.Errorf("got %s, want %s",
				indexed.blockHash, blockHash),
				slog.Int("height", int(height)),
			)
			scanBlock = true
		}

		if scanBlock {
			block, err := s.esplora.GetRawBlock(ctx, blockHash)
			if err != nil {
				return fmt.Errorf("get block at %d: %w", height,
					err)
			}

			matchedTxs = block.Transactions
		} else if hasIndexed {
			matchedTxs = indexed.txs
		}

		relevantTxs, err := scan.filterBlockTxs(
			matchedTxs, blockMeta.Time,
		)
		if err != nil {
			return fmt.Errorf("filter rescan block %d: %w", height,
				err)
		}

		// Queue FilteredBlockConnected so btcwallet processes
		// any relevant transactions via addRelevantTx.
		pending = append(pending,
			chain.FilteredBlockConnected{
				Block:       &blockMeta,
				RelevantTxs: relevantTxs,
			},
		)

		// Queue BlockConnected so btcwallet advances its
		// sync height via connectBlock → SetSyncedTo.
		// This must follow FilteredBlockConnected so that
		// relevant transactions are recorded before the
		// sync height advances past them.
		pending = append(pending,
			chain.BlockConnected(blockMeta),
		)
	}

	// btcwallet only marks its chain view synchronized after this terminal
	// notification. Advancing SyncedTo without it leaves channel funding
	// disabled even though every block has been processed.
	pending = append(pending, &chain.RescanFinished{
		Hash:   &finalHash,
		Height: tipHeight,
		Time:   finalTime,
	})

	s.log.InfoS(ctx, "Chain rescan complete",
		slog.Int("tip_height", int(tipHeight)),
		slog.Int("pending_notifications", len(pending)),
	)

	s.mu.Lock()
	s.addWatches(scan)
	s.queueLegacy(pending...)
	s.mu.Unlock()

	return nil
}

// indexedBlockTxs groups relevant transactions by the indexed block hash
// they were confirmed in.
type indexedBlockTxs struct {
	blockHash chainhash.Hash
	txs       []*wire.MsgTx
}

// rescanRelevantTxs returns, grouped by block height, every confirmed
// transaction between startHeight and tipHeight that pays to one of
// addrScripts or spends one of outpoints.
//
// It probes the address index rather than reading blocks. The scripts
// behind the watched outpoints are probed too: a transaction spending one
// is relevant even when it pays none of the rescanned addresses, and
// Esplora lists a transaction in the history of every script it touches,
// including those it spends from.
//
// Results are clamped to [startHeight, tipHeight] — the index is live and
// can report a height outside the range the caller asked to rescan.
func (s *EsploraChainService) rescanRelevantTxs(ctx context.Context,
	addrScripts map[string]struct{},
	outpoints map[wire.OutPoint]btcaddr.Address,
	startHeight, tipHeight int32) (map[int32]indexedBlockTxs, error) {

	probes := make(map[string]struct{}, len(addrScripts))
	for script := range addrScripts {
		probes[script] = struct{}{}
	}
	for _, addr := range outpoints {
		pkScript, err := txscript.PayToAddrScript(addr)
		if err != nil {
			return nil, fmt.Errorf("derive watched outpoint "+
				"script: %w", err)
		}
		probes[string(pkScript)] = struct{}{}
	}

	// Deduplicate across scripts: one transaction commonly touches
	// several of the wallet's own scripts, and it must be reported once.
	type indexedLocation struct {
		height    int32
		blockHash chainhash.Hash
	}
	seen := make(map[chainhash.Hash]indexedLocation)
	byHeight := make(map[int32]indexedBlockTxs)

	for script := range probes {
		refs, err := s.scriptHistoryToHeight(
			ctx, []byte(script), startHeight,
		)
		if err != nil {
			return nil, err
		}

		for _, ref := range refs {
			if !ref.Status.Confirmed {
				continue
			}

			height, blockHash, err := indexedBlock(ref)
			if err != nil {
				return nil, err
			}
			if height < startHeight || height > tipHeight {
				continue
			}

			txid, err := chainhash.NewHashFromStr(ref.Txid)
			if err != nil {
				return nil, fmt.Errorf("parse history txid "+
					"%q: %w", ref.Txid, err)
			}
			location := indexedLocation{
				height:    height,
				blockHash: blockHash,
			}
			if previous, dup := seen[*txid]; dup {
				if previous != location {
					return nil, fmt.Errorf("history tx %s "+
						"has conflicting block "+
						"locations", txid)
				}

				continue
			}
			seen[*txid] = location

			tx, err := s.esplora.GetRawTx(ctx, *txid)
			if err != nil {
				return nil, fmt.Errorf("get rescan tx %s: %w",
					txid, err)
			}

			// Match after ordering: a later transaction can spend
			// a wallet output first discovered in this very scan.
			indexed := byHeight[height]
			if len(indexed.txs) > 0 &&
				indexed.blockHash != blockHash {
				return nil, fmt.Errorf("history height %d has "+
					"conflicting block hashes", height)
			}
			indexed.blockHash = blockHash
			indexed.txs = append(indexed.txs, tx)
			byHeight[height] = indexed
		}
	}

	for height, indexed := range byHeight {
		ordered, err := sortTxsByDependency(indexed.txs)
		if err != nil {
			return nil, fmt.Errorf("order indexed txs at %d: %w",
				height, err)
		}
		indexed.txs = ordered
		byHeight[height] = indexed
	}

	return byHeight, nil
}

// addWatches merges a validated watch set under the service lock.
func (s *EsploraChainService) addWatches(w esploraWatches) {
	if s.scripts == nil {
		s.esploraWatches = newEsploraWatches()
	}

	maps.Copy(s.scripts, w.scripts)
	maps.Copy(s.watchedOutpoints, w.watchedOutpoints)
}

// NotifyReceived registers live addresses on the legacy stream.
func (s *EsploraChainService) NotifyReceived(addrs []btcaddr.Address) error {
	return s.WatchAddrsFromTip(s.requestContext(), addrs)
}

// WatchAddrsFromTip registers live addresses without a historical rescan.
func (s *EsploraChainService) WatchAddrsFromTip(ctx context.Context,
	addrs []btcaddr.Address) error {

	if err := ctx.Err(); err != nil {
		return err
	}

	scripts, err := watchScripts(addrs)
	if err != nil {
		return err
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	if err := ctx.Err(); err != nil {
		return err
	}

	s.addWatches(esploraWatches{scripts: scripts})

	return nil
}

// NotifySpent watches for confirmed spends on the legacy stream.
func (s *EsploraChainService) NotifySpent(points []*wire.OutPoint) error {
	watches := newEsploraWatches()
	for i, point := range points {
		if point == nil {
			return fmt.Errorf("%w: nil outpoint %d",
				chain.ErrInvalidParam, i)
		}

		watches.watchedOutpoints[*point] = struct{}{}
	}

	s.mu.Lock()
	s.addWatches(watches)
	s.mu.Unlock()

	return nil
}

// NotifyBlocks is a no-op because the polling loop always sends
// BlockConnected notifications for new blocks.
func (s *EsploraChainService) NotifyBlocks() error {
	return nil
}

// Notifications returns the read-only channel that btcwallet uses to
// receive chain events (BlockConnected, FilteredBlockConnected,
// RelevantTx, RescanProgress, RescanFinished, ClientConnected).
func (s *EsploraChainService) Notifications() <-chan interface{} {
	s.mu.Lock()
	s.legacyActive = true
	s.mu.Unlock()

	return s.notifications
}

// BackEnd returns the name of this chain backend implementation.
func (s *EsploraChainService) BackEnd() string {
	return "esplora"
}

// TestMempoolAccept validates transactions against mempool policy
// without broadcasting them. This uses the Esplora POST /txs/test
// endpoint which proxies to Bitcoin Core's testmempoolaccept RPC.
func (s *EsploraChainService) TestMempoolAccept(txns []*wire.MsgTx,
	maxFeeRate float64) ([]*btcjson.TestMempoolAcceptResult, error) {

	esploraResults, err := s.esplora.TestMempoolAccept(
		s.requestContext(), txns, maxFeeRate,
	)
	if err != nil {
		return nil, err
	}

	// Convert from Esplora response format to btcjson format.
	results := make(
		[]*btcjson.TestMempoolAcceptResult, len(esploraResults),
	)
	for i, r := range esploraResults {
		result := &btcjson.TestMempoolAcceptResult{
			Txid:         r.Txid,
			Wtxid:        r.Wtxid,
			Allowed:      r.Allowed,
			Vsize:        r.Vsize,
			RejectReason: r.RejectReason,
		}

		if r.Fees != nil {
			result.Fees = &btcjson.TestMempoolAcceptFees{
				Base: r.Fees.Base,
			}
		}

		results[i] = result
	}

	return results, nil
}

// MapRPCErr maps Bitcoin Core reject reasons returned by Esplora to the
// sentinel errors expected by btcwallet and lnd.
func (s *EsploraChainService) MapRPCErr(rpcErr error) error {
	for code := chain.ErrMissingInputsOrSpent; code <=
		chain.ErrBadWitnessNonStandard; code++ {

		if chainErrorMatches(rpcErr, code.Error()) {
			return code
		}
	}

	for message, mappedErr := range chain.Bitcoind28ErrMap {
		if chainErrorMatches(rpcErr, message) {
			return mappedErr
		}
	}

	return fmt.Errorf("%w: %w", chain.ErrUndefined, rpcErr)
}

// chainErrorMatches normalizes Core's dashed reject reasons before matching.
func chainErrorMatches(err error, pattern string) bool {
	errText := strings.ReplaceAll(err.Error(), "-", " ")
	pattern = strings.ReplaceAll(pattern, "-", " ")

	return strings.Contains(
		strings.ToLower(errText), strings.ToLower(pattern),
	)
}

// handleChainEvents drains the unified chain stream and translates
// each event into btcwallet chain notifications. Using a single
// subscription delivers ReorgEvent and TipBlock updates in producer
// order through one channel, which is what guarantees
// BlockDisconnected lands on btcwallet's notification queue before
// the BlockConnected events for the replacement chain (btcwallet's
// disconnectBlock would otherwise refuse the rollback if the cached
// hash at that height had already been overwritten by a stale
// BlockConnected).
func (s *EsploraChainService) handleChainEvents(ctx context.Context,
	sub *ChainSubscription) {

	defer s.wg.Done()
	defer sub.Cancel()
	defer func() {
		s.mu.Lock()
		defer s.mu.Unlock()

		for reader := range s.subs {
			reader.closeLocked(nil)
		}
		s.subs = nil
	}()

	for {
		select {
		case ev, ok := <-sub.Updates():
			if !ok {
				return
			}

			switch {
			case ev.Reorg != nil:
				s.processReorgEvent(ctx, ev.Reorg)

			case ev.Tip != nil:
				s.processTipEvent(ctx, ev.Tip)
			}

		case <-sub.Quit():
			return

		case <-ctx.Done():
			return

		case <-s.quit:
			return
		}
	}
}

// defaultMaxGapFillPerTipEvent caps how many missed heights one
// processTipEvent invocation will walk before yielding back to the
// handleTipEvents loop. The cap is a safety belt for pathological
// cases (a long Esplora outage where the chain service has fallen far
// behind the live tip and no Rescan was triggered) — under steady-
// state operation each TipBlock event triggers at most one gap-fill
// height, so the cap is essentially never hit. 256 is well above any
// realistic burst of consecutive previously-failed events while still
// bounding each invocation's wall-clock to well under one second of
// Esplora HTTP under typical mempool.space latency. Overridable via
// WithMaxGapFillPerTipEvent for tests that need to exercise the
// per-event cap branch without producing 256+ heights of traffic.
const defaultMaxGapFillPerTipEvent int32 = 256

// processReorgEvent translates a ReorgEvent into chain.BlockDisconnected
// notifications. The replacement Connected blocks arrive separately on
// the tip stream and are processed by processTipEvent in the usual way;
// emitting Disconnected here is what lets btcwallet roll back the
// reorged-out heights via its disconnectBlock path before it re-sees
// the canonical chain. Newest height is disconnected first so btcwallet
// walks back from its own cached tip.
//
// After emitting the disconnects, s.bestBlock is rolled back to
// event.ForkHeight so the subsequent replacement-chain TipBlock events
// (which arrive at heights forkHeight+1..newTipHeight) pass
// processTipEvent's "event.Height <= lastDelivered" duplicate guard.
// Without this rollback, the replacement BlockConnected events would
// silently be dropped because s.bestBlock still points at the old tip.
// The Hash is intentionally cleared because the reorg event does not
// carry the fork-point hash; the next BlockConnected fully repopulates
// s.bestBlock and only the Height is load-bearing for the duplicate
// guard.
func (s *EsploraChainService) processReorgEvent(ctx context.Context,
	event *ReorgEvent) {

	if event == nil {
		return
	}

	s.mu.Lock()
	for i := len(event.Disconnected) - 1; i >= 0; i-- {
		hash := event.Disconnected[i]
		height := event.ForkHeight + int32(i) + 1

		meta := wtxmgr.BlockMeta{
			Block: wtxmgr.Block{
				Hash:   hash,
				Height: height,
			},
		}

		s.queueLegacy(chain.BlockDisconnected(meta))
		for sub := range s.subs {
			sub.sendLocked(chain.Event{
				Type:  chain.EventBlockDisconnected,
				Block: &meta,
			})
		}
	}

	if s.bestBlock.Height > event.ForkHeight {
		s.bestBlock = waddrmgr.BlockStamp{
			Height: event.ForkHeight,
		}
	}
	s.mu.Unlock()

	s.log.InfoS(ctx, "Chain service emitted BlockDisconnected",
		slog.Int("fork_height", int(event.ForkHeight)),
		slog.Int("disconnected", len(event.Disconnected)),
	)
}

// processTipEvent applies one TipBlock to btcwallet's notification
// channel. The chain service owns its own delivery cursor
// (s.bestBlock); this function first walks any gap between
// s.bestBlock.Height and event.Height-1 — re-emitting heights that
// were missed by previously failed events — and only then processes
// the current event. The per-height worker (deliverHeight) advances
// s.bestBlock monotonically on success and leaves it untouched on
// failure, so a transient /block/:hash/raw outage no longer strands a
// height between btcwallet's view and the chain tip: the next
// TipBlock event re-walks whatever stretch is missing.
//
// The full block is only fetched when there is a watched address or
// outpoint; without watchers there can be no relevant transactions, so
// the EsploraClient's raw-block call (and the associated bandwidth)
// is skipped.
func (s *EsploraChainService) processTipEvent(ctx context.Context,
	event *TipBlock) {

	if event == nil || event.Header == nil {
		return
	}

	s.mu.Lock()
	lastDelivered := s.bestBlock.Height
	s.mu.Unlock()

	// Duplicate or out-of-order event. This can happen on a
	// subscribe-time race or if a retry path emits an event already
	// covered by an earlier successful delivery. Nothing to do.
	if event.Height <= lastDelivered {
		return
	}

	// Keep the legacy cursor pinned on failure. A managed syncer waits
	// indefinitely for the next event, so retire it with the error to
	// trigger catch-up even if no further blocks arrive.
	err := s.fillGap(ctx, lastDelivered, event.Height-1)
	if err == nil {
		err = s.deliverHeight(ctx, event)
	}
	if err == nil || ctx.Err() != nil {
		return
	}

	s.log.WarnS(ctx, "Chain service block delivery failed",
		err,
		slog.Int("tip_height", int(event.Height)),
	)
	s.mu.Lock()
	for sub := range s.subs {
		sub.closeLocked(err)
	}
	s.mu.Unlock()
}

// fillGap walks missed heights in order, bounding work per tip event. Only
// hash-addressed headers are cacheable; resolve heights against the live
// chain so a reorg during an outage cannot replay a stale height mapping.
func (s *EsploraChainService) fillGap(ctx context.Context, start,
	end int32) error {

	walkEnd := end
	if end-start > s.maxGapFillPerTipEvent {
		walkEnd = start + s.maxGapFillPerTipEvent
	}

	for h := start + 1; h <= walkEnd; h++ {
		hash, err := s.esplora.GetBlockHashByHeight(ctx, h)
		if err != nil {
			return fmt.Errorf("gap hash at %d: %w", h, err)
		}

		header, err := s.esplora.GetBlockHeader(ctx, hash)
		if err != nil {
			return fmt.Errorf("gap header at %d: %w", h, err)
		}

		err = s.deliverHeight(ctx, &TipBlock{
			Height: h, Hash: hash, Header: header,
		})
		if err != nil {
			return err
		}
	}
	if walkEnd < end {
		return fmt.Errorf("gap fill reached limit at %d of %d", walkEnd,
			end)
	}

	return nil
}

// hasWatches reports whether any reader needs a block body. Caller holds mu.
func (s *EsploraChainService) hasWatches() bool {
	if len(s.scripts)+len(s.watchedOutpoints) > 0 {
		return true
	}

	for sub := range s.subs {
		w := &sub.watches
		if len(w.scripts)+len(w.watchedOutpoints) > 0 {
			return true
		}
	}

	return false
}

// deliverHeight uses the hash-verified block or header for the parent link.
// A first watch installed during a header request must be included before
// publishing, otherwise the wallet could advance past a matching payment.
func (s *EsploraChainService) deliverHeight(ctx context.Context,
	tip *TipBlock) error {

	s.mu.Lock()
	needBlock := s.hasWatches()
	s.mu.Unlock()

	if !needBlock {
		header, err := s.esplora.GetRawBlockHeader(ctx, tip.Hash)
		if err != nil {
			return fmt.Errorf("header at %d: %w", tip.Height, err)
		}

		s.mu.Lock()
		if !s.hasWatches() {
			defer s.mu.Unlock()

			return s.publishBlock(tip, header.PrevBlock, nil)
		}
		s.mu.Unlock()
	}

	block, err := s.esplora.GetRawBlock(ctx, tip.Hash)
	if err != nil {
		return fmt.Errorf("block at %d: %w", tip.Height, err)
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	return s.publishBlock(tip, block.Header.PrevBlock, block.Transactions)
}

// publishBlock filters independently under mu so a watch cannot race the
// cursor advance. Only legacy consumers receive a separate BlockConnected.
func (s *EsploraChainService) publishBlock(tip *TipBlock, prev chainhash.Hash,
	txs []*wire.MsgTx) error {

	meta := wtxmgr.BlockMeta{
		Block: wtxmgr.Block{
			Hash:   tip.Hash,
			Height: tip.Height,
		},
		Time: time.Unix(tip.Header.Timestamp, 0),
	}

	legacy, err := s.filterBlockTxs(txs, meta.Time)
	if err != nil {
		return err
	}

	for sub := range s.subs {
		records, err := sub.watches.filterBlockTxs(txs, meta.Time)
		if err != nil {
			sub.closeLocked(err)

			continue
		}

		sub.sendLocked(chain.Event{
			Type:        chain.EventBlockConnected,
			Block:       &meta,
			PrevBlock:   prev,
			RelevantTxs: records,
		})
	}

	s.queueLegacy(chain.FilteredBlockConnected{
		Block:       &meta,
		PrevBlock:   prev,
		RelevantTxs: legacy,
	}, chain.BlockConnected(meta))

	s.bestBlock = waddrmgr.BlockStamp{
		Height:    meta.Height,
		Hash:      meta.Hash,
		Timestamp: meta.Time,
	}

	return nil
}

// filterBlockTxs learns only owned outputs, in block order, so a later
// transaction spending one of them matches even within the same block.
func (w *esploraWatches) filterBlockTxs(txs []*wire.MsgTx,
	blockTime time.Time) ([]*wtxmgr.TxRecord, error) {

	if len(w.scripts)+len(w.watchedOutpoints) == 0 {
		return nil, nil
	}

	var records []*wtxmgr.TxRecord
	for _, tx := range txs {
		if !w.txMatchesLiveWatches(tx, w.scripts) {
			continue
		}

		rec, err := wtxmgr.NewTxRecordFromMsgTx(tx, blockTime)
		if err != nil {
			return nil, fmt.Errorf("record %s: %w", tx.TxHash(),
				err)
		}

		records = append(records, rec)
		for i, out := range tx.TxOut {
			if _, ok := w.scripts[string(out.PkScript)]; !ok {
				continue
			}

			w.watchedOutpoints[wire.OutPoint{
				Hash: rec.Hash, Index: uint32(i),
			}] = struct{}{}
		}
	}

	return records, nil
}

// txMatchesLiveWatches includes input-only spends such as external sweeps.
func (w *esploraWatches) txMatchesLiveWatches(tx *wire.MsgTx,
	scripts map[string]struct{}) bool {

	for _, in := range tx.TxIn {
		if _, ok := w.watchedOutpoints[in.PreviousOutPoint]; ok {
			return true
		}
	}

	for _, out := range tx.TxOut {
		if _, ok := scripts[string(out.PkScript)]; ok {
			return true
		}
	}

	return false
}

// Compile-time check that EsploraChainService implements
// chain.Interface.
var _ chain.Interface = (*EsploraChainService)(nil)
