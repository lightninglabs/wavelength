package channelruntime

import (
	"bytes"
	"context"
	"testing"

	"github.com/btcsuite/btcd/btcec/v2"
	"github.com/btcsuite/btcd/chainhash/v2"
	"github.com/btcsuite/btcd/wire/v2"
	"github.com/lightninglabs/wavelength/arkchannel"
	"github.com/lightninglabs/wavelength/chainsource"
	"github.com/lightningnetwork/lnd/keychain"
	"github.com/lightningnetwork/lnd/lnwire"
	"github.com/stretchr/testify/require"
)

type heightOnlyChainBackend struct {
	chainsource.ChainBackend
	height int32
}

func (b heightOnlyChainBackend) BestBlock(context.Context) (int32,
	chainhash.Hash, error) {

	return b.height, chainhash.Hash{}, nil
}

type laterHeightBackend struct {
	heightOnlyChainBackend
	register func(context.Context, *chainhash.Hash, []byte, uint32,
		uint32, bool) (*chainsource.ConfRegistration, error)
}

func (b *laterHeightBackend) RegisterConf(ctx context.Context,
	txid *chainhash.Hash, script []byte, confs, hint uint32,
	includeBlock bool) (*chainsource.ConfRegistration, error) {

	return b.register(ctx, txid, script, confs, hint, includeBlock)
}

func testKeyDescriptor(t *testing.T, seed byte) keychain.KeyDescriptor {
	t.Helper()

	privKey, _ := btcec.PrivKeyFromBytes(bytes.Repeat([]byte{seed}, 32))

	return keychain.KeyDescriptor{
		KeyLocator: keychain.KeyLocator{
			Family: 210,
			Index:  uint32(seed),
		},
		PubKey: privKey.PubKey(),
	}
}

func testPrePONRTerms(t *testing.T) arkchannel.Terms {
	t.Helper()

	newKey := func() [33]byte {
		privateKey, err := btcec.NewPrivateKey()
		require.NoError(t, err)
		var key [33]byte
		copy(key[:], privateKey.PubKey().SerializeCompressed())

		return key
	}

	return arkchannel.Terms{
		ID: arkchannel.ID{
			1,
			2,
			3,
		},
		Kind:   arkchannel.KindPromotion,
		Funder: arkchannel.PartyClient,
		PendingChannelID: [32]byte{
			4, 5, 6,
		},
		ReservedSCID: lnwire.ShortChannelID{
			BlockHeight: 16_000_000, TxIndex: 1,
		}.ToUint64(),
		Capacity:      100_000,
		ClientNodeKey: newKey(),
		HubNodeKey:    newKey(),
		VTXO: arkchannel.VTXOTerms{
			ClientArkKey: newKey(), HubArkKey: newKey(),
			ArkOperatorKey: newKey(), ClientChannelKey: newKey(),
			HubChannelKey: newKey(), FunderKey: newKey(),
			ChannelDelay: 144, FunderDelay: 576, MinExitDelay: 144,
		},
	}
}

func testPrePONRBinding(t *testing.T,
	terms arkchannel.Terms) arkchannel.VTXOBinding {

	t.Helper()
	policy, pkScript, err := terms.VTXO.Artifacts()
	require.NoError(t, err)
	tx := wire.NewMsgTx(2)
	tx.AddTxIn(&wire.TxIn{PreviousOutPoint: wire.OutPoint{
		Hash: chainhash.Hash{10},
	}})
	tx.AddTxOut(&wire.TxOut{
		Value:    int64(terms.Capacity + arkchannel.DefaultBackingFee),
		PkScript: pkScript,
	})
	var raw bytes.Buffer
	require.NoError(t, tx.Serialize(&raw))
	sessionID := [32]byte(tx.TxHash())

	return arkchannel.VTXOBinding{
		OORSessionID: sessionID,
		OutPoint: wire.OutPoint{
			Hash: chainhash.Hash(sessionID),
		},
		Amount:         terms.Capacity + arkchannel.DefaultBackingFee,
		ArkTransaction: raw.Bytes(),
		PolicyTemplate: policy,
		PkScript:       pkScript,
	}
}
