package tapassets

import (
	"context"
	"fmt"
	"slices"
	"testing"
	"time"

	"github.com/btcsuite/btcd/chainhash/v2"
	"github.com/btcsuite/btcd/wire/v2"
	tapsdk "github.com/lightninglabs/tap-sdk"
	"github.com/stretchr/testify/require"
)

// fakeOnboardingProofClient serves asset wallet UTXOs, transfers, and proof
// exports keyed by anchor outpoint. Like an asset backend, it omits anchors
// under an active lease, and lists the records in hidden only to an all-types
// query.
type fakeOnboardingProofClient struct {
	utxos     map[string]*tapsdk.ManagedUtxo
	unique    map[string]*tapsdk.ManagedUtxo
	hidden    map[tapsdk.Outpoint][]*tapsdk.AssetRecord
	transfers []*tapsdk.AssetTransfer
	exported  []tapsdk.Outpoint
}

func (f *fakeOnboardingProofClient) ListUtxos(_ context.Context,
	req *tapsdk.ListUtxosRequest) (map[string]*tapsdk.ManagedUtxo, error) {

	allTypes := req.ScriptKeyType != nil && req.ScriptKeyType.AllTypes
	onlyUnique := req.ScriptKeyType != nil &&
		req.ScriptKeyType.ExplicitType != nil &&
		*req.ScriptKeyType.ExplicitType ==
			tapsdk.ScriptKeyTypeUniquePedersen
	onlyBIP86 := req.ScriptKeyType == nil ||
		(req.ScriptKeyType.ExplicitType != nil &&
			*req.ScriptKeyType.ExplicitType ==
				tapsdk.ScriptKeyTypeBIP86)

	utxos := make(map[string]*tapsdk.ManagedUtxo)
	addSet := func(src map[string]*tapsdk.ManagedUtxo) {
		for key, utxo := range src {
			if !req.IncludeLeased &&
				utxo.LeaseExpiryUnix > time.Now().Unix() {

				continue
			}
			listed := *utxo
			listed.Assets = slices.Clone(utxo.Assets)
			if existing, ok := utxos[key]; ok {
				existing.Assets = append(
					existing.Assets, listed.Assets...,
				)
			} else {
				utxos[key] = &listed
			}
		}
	}
	if onlyBIP86 || allTypes {
		addSet(f.utxos)
		// Match tapd and the embedded engine, which widen BIP-86
		// queries to include UniquePedersen keys.
		addSet(f.unique)
	}
	if onlyUnique {
		addSet(f.unique)
	}
	if allTypes {
		for _, utxo := range utxos {
			utxo.Assets = append(
				utxo.Assets, f.hidden[utxo.OutPoint]...,
			)
		}
	}

	return utxos, nil
}

func (f *fakeOnboardingProofClient) ListTransfers(_ context.Context,
	req *tapsdk.ListTransfersRequest) ([]*tapsdk.AssetTransfer, error) {

	var transfers []*tapsdk.AssetTransfer
	for _, transfer := range f.transfers {
		if transfer.AnchorTxid == req.AnchorTxid {
			transfers = append(transfers, transfer)
		}
	}

	return transfers, nil
}

func (f *fakeOnboardingProofClient) ExportProof(_ context.Context,
	ref tapsdk.AssetRef, _ tapsdk.PubKey, outpoint *tapsdk.Outpoint) (
	*tapsdk.ProofFile, error) {

	if _, ok := ref.AssetID(); !ok {
		return nil, fmt.Errorf("proof export needs an asset ID")
	}
	f.exported = append(f.exported, *outpoint)

	return &tapsdk.ProofFile{
		RawProofFile: []byte(
			fmt.Sprintf("proof-%x-%d", outpoint.Txid[:2],
				outpoint.Index),
		),
	}, nil
}

// proofTestOutpoint returns a distinct outpoint for fixture index i.
func proofTestOutpoint(i byte) tapsdk.Outpoint {
	return tapsdk.Outpoint{Txid: tapsdk.Hash{i}, Index: uint32(i)}
}

// ownedUtxo returns an asset anchor holding amount units of one issuance.
func ownedUtxo(i byte, issuance tapsdk.AssetID, ref tapsdk.AssetRef,
	amount uint64) *tapsdk.ManagedUtxo {

	return &tapsdk.ManagedUtxo{
		OutPoint: proofTestOutpoint(i),
		Assets: []*tapsdk.AssetRecord{{
			AssetRef: ref,
			Genesis: tapsdk.IssuanceGenesis{
				IssuanceID: issuance,
			},
			Amount: amount,
		}},
	}
}

// TestSelectOnboardingProofs checks which asset anchors fund an onboarding.
func TestSelectOnboardingProofs(t *testing.T) {
	t.Parallel()

	first := tapsdk.AssetID{1}
	second := tapsdk.AssetID{2}
	ref := tapsdk.AssetRefFromAssetID(first)
	otherRef := tapsdk.AssetRefFromAssetID(second)

	leased := func(utxo *tapsdk.ManagedUtxo,
		expiry time.Duration) *tapsdk.ManagedUtxo {

		utxo.LeaseOwner = []byte("lease")
		utxo.LeaseExpiryUnix = time.Now().Add(expiry).Unix()

		return utxo
	}

	tests := []struct {
		name    string
		utxos   []*tapsdk.ManagedUtxo
		hidden  map[tapsdk.Outpoint][]*tapsdk.AssetRecord
		ref     tapsdk.AssetRef
		amount  uint64
		want    []byte
		wantErr string
	}{{
		name: "smallest covering anchor",
		utxos: []*tapsdk.ManagedUtxo{
			ownedUtxo(1, first, ref, 300),
			ownedUtxo(2, first, ref, 700),
			ownedUtxo(3, first, ref, 500),
		},
		ref:    ref,
		amount: 400,
		want: []byte{
			3,
		},
	}, {
		name: "largest anchors accumulate",
		utxos: []*tapsdk.ManagedUtxo{
			ownedUtxo(1, first, ref, 100),
			ownedUtxo(2, first, ref, 300),
			ownedUtxo(3, first, ref, 400),
		},
		ref:    ref,
		amount: 600,
		want: []byte{
			3,
			2,
		},
	}, {
		name: "multi-issuance grouped anchors combine",
		utxos: []*tapsdk.ManagedUtxo{
			ownedUtxo(1, tapsdk.AssetID{1}, ref, 800),
			ownedUtxo(2, tapsdk.AssetID{2}, ref, 800),
			ownedUtxo(3, tapsdk.AssetID{3}, ref, 800),
			ownedUtxo(4, tapsdk.AssetID{4}, ref, 800),
			ownedUtxo(5, tapsdk.AssetID{5}, ref, 800),
		},
		ref:    ref,
		amount: 4000,
		want: []byte{
			5,
			4,
			3,
			2,
			1,
		},
	}, {
		name: "single anchor holding multiple issuances of same group",
		utxos: []*tapsdk.ManagedUtxo{{
			OutPoint: proofTestOutpoint(1),
			Assets: []*tapsdk.AssetRecord{
				ownedUtxo(0, first, ref, 300).Assets[0],
				ownedUtxo(0, second, ref, 400).Assets[0],
			},
		}},
		ref:    ref,
		amount: 600,
		want: []byte{
			1,
			1,
		},
	}, {
		name: "other assets and shared anchors skipped",
		utxos: []*tapsdk.ManagedUtxo{
			ownedUtxo(1, second, otherRef, 900),
			{
				OutPoint: proofTestOutpoint(2),
				Assets: []*tapsdk.AssetRecord{
					ownedUtxo(0, first, ref, 900).Assets[0],
					ownedUtxo(0, second, otherRef, 1).
						Assets[0],
				},
			},
			ownedUtxo(3, first, ref, 500),
		},
		ref:    ref,
		amount: 500,
		want: []byte{
			3,
		},
	}, {
		name: "anchor sharing a non-BIP-86 record skipped",
		utxos: []*tapsdk.ManagedUtxo{
			ownedUtxo(1, first, ref, 500),
			ownedUtxo(2, first, ref, 900),
		},
		hidden: map[tapsdk.Outpoint][]*tapsdk.AssetRecord{
			proofTestOutpoint(1): ownedUtxo(0, second, otherRef, 1).
				Assets,
		},
		ref:    ref,
		amount: 400,
		want: []byte{
			2,
		},
	}, {
		name: "leased anchor skipped",
		utxos: []*tapsdk.ManagedUtxo{
			leased(ownedUtxo(1, first, ref, 900), time.Hour),
		},
		ref:     ref,
		amount:  500,
		wantErr: "no asset UTXO holds the asset alone",
	}, {
		name: "expired lease selected",
		utxos: []*tapsdk.ManagedUtxo{
			leased(ownedUtxo(1, first, ref, 900), -time.Hour),
		},
		ref:    ref,
		amount: 500,
		want: []byte{
			1,
		},
	}, {
		name: "insufficient",
		utxos: []*tapsdk.ManagedUtxo{
			ownedUtxo(1, first, ref, 100),
			ownedUtxo(2, first, ref, 200),
		},
		ref:     ref,
		amount:  500,
		wantErr: "asset wallet holds at most 300 units, need 500",
	}, {
		name: "zero amount",
		utxos: []*tapsdk.ManagedUtxo{
			ownedUtxo(1, first, ref, 100),
		},
		ref:     ref,
		wantErr: "onboarding amount is required",
	}}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()

			client := &fakeOnboardingProofClient{
				utxos:  make(map[string]*tapsdk.ManagedUtxo),
				hidden: test.hidden,
			}
			for idx, utxo := range test.utxos {
				client.utxos[fmt.Sprint(idx)] = utxo
			}

			proofs, err := SelectOnboardingProofs(
				t.Context(), client, test.ref.String(),
				test.amount,
			)
			if test.wantErr != "" {
				require.ErrorContains(t, err, test.wantErr)

				return
			}
			require.NoError(t, err)

			want := make([]tapsdk.Outpoint, 0, len(test.want))
			for _, idx := range test.want {
				want = append(want, proofTestOutpoint(idx))
			}
			require.Equal(t, want, client.exported)
			require.Len(t, proofs, len(want))
		})
	}
}

// TestSelectOnboardingProofsMultiIssuance checks that grouped tranches fund
// one onboarding together while enforcing MaxTransitionInputs per issuance.
func TestSelectOnboardingProofsMultiIssuance(t *testing.T) {
	t.Parallel()

	first, second := tapsdk.AssetID{1}, tapsdk.AssetID{2}
	makeAnchor := func(idx byte, issuance tapsdk.AssetID,
		amount uint64) ownedAssetAnchor {

		op := proofTestOutpoint(idx)

		return ownedAssetAnchor{
			outpoint: op,
			records: []ownedAssetRecord{{
				outpoint:   op,
				issuanceID: issuance,
				amount:     amount,
			}},
			amount:    amount,
			issuances: 1,
		}
	}

	// Two issuances of 300 each cover an onboarding of 500 units.
	tranches := []ownedAssetAnchor{
		makeAnchor(1, first, 300),
		makeAnchor(2, second, 300),
	}
	selected, err := selectOwnedAssetAnchors(tranches, 500)
	require.NoError(t, err)
	require.Len(t, selected, 2)

	// One issuance alone still respects MaxTransitionInputs.
	dustFirst := make([]ownedAssetAnchor, 0, MaxTransitionInputs+1)
	for idx := range MaxTransitionInputs + 1 {
		dustFirst = append(dustFirst, makeAnchor(byte(idx), first, 1))
	}
	_, err = selectOwnedAssetAnchors(dustFirst, MaxTransitionInputs)
	require.NoError(t, err)
	_, err = selectOwnedAssetAnchors(dustFirst, MaxTransitionInputs+1)
	require.ErrorIs(t, err, ErrTooManyTransitionInputs)

	// MaxTransitionInputs applies per issuance, so MaxTransitionInputs from
	// first plus MaxTransitionInputs from second can be combined.
	dustBoth := slices.Clone(dustFirst[:MaxTransitionInputs])
	for idx := range MaxTransitionInputs {
		dustBoth = append(
			dustBoth,
			makeAnchor(
				byte(100+idx), second, 1,
			),
		)
	}
	selected, err = selectOwnedAssetAnchors(
		dustBoth, 2*MaxTransitionInputs,
	)
	require.NoError(t, err)
	require.Len(t, selected, 2*MaxTransitionInputs)

	// A single anchor covering the amount is preferred over dust.
	whole := makeAnchor(0xff, second, MaxTransitionInputs+1)
	selected, err = selectOwnedAssetAnchors(
		append(dustFirst, whole), MaxTransitionInputs+1,
	)
	require.NoError(t, err)
	require.Equal(t, []ownedAssetAnchor{whole}, selected)
}

// TestExportOnboardedProofsMultiIssuance checks that all issuance leaves on a
// confirmed onboarding output are exported in deterministic issuance order.
func TestExportOnboardedProofsMultiIssuance(t *testing.T) {
	t.Parallel()

	first := tapsdk.AssetID{1}
	second := tapsdk.AssetID{2}
	txid := chainhash.Hash{9}
	outpoint := wire.OutPoint{Hash: txid, Index: 0}
	transfer := &tapsdk.AssetTransfer{
		AnchorTxid: txid.String(),
		AnchorTxBlockHash: [32]byte{
			1,
		},
		AnchorTxBlockHeight: 120,
		Outputs: []tapsdk.TransferOutput{{
			AnchorOutpoint: sdkOutpoint(outpoint),
			IssuanceID:     second,
			ScriptKey: tapsdk.PubKey{
				2,
			},
			Amount: 400,
		}, {
			AnchorOutpoint: sdkOutpoint(outpoint),
			IssuanceID:     first,
			ScriptKey: tapsdk.PubKey{
				1,
			},
			Amount: 600,
		}},
	}
	client := &fakeOnboardingProofClient{
		transfers: []*tapsdk.AssetTransfer{
			transfer,
		},
	}

	proofs, height, err := ExportOnboardedProofs(
		t.Context(), client, outpoint,
	)
	require.NoError(t, err)
	require.Equal(t, uint32(120), height)
	require.Len(t, proofs, 2)
	require.Equal(t, first, proofs[0].IssuanceID)
	require.EqualValues(t, 600, proofs[0].Amount)
	require.Equal(t, second, proofs[1].IssuanceID)
	require.EqualValues(t, 400, proofs[1].Amount)
}

// TestExportOnboardedProofsPendingAndMissing checks that ExportOnboardedProofs
// waits for confirmation and rejects unknown outpoints.
func TestExportOnboardedProofsPendingAndMissing(t *testing.T) {
	t.Parallel()

	issuance := tapsdk.AssetID{7}
	txid := chainhash.Hash{9}
	outpoint := wire.OutPoint{Hash: txid, Index: 0}
	transfer := &tapsdk.AssetTransfer{
		AnchorTxid: txid.String(),
		Outputs: []tapsdk.TransferOutput{{
			AnchorOutpoint: sdkOutpoint(wire.OutPoint{
				Hash: txid, Index: 1,
			}),
			IssuanceID: issuance,
		}, {
			AnchorOutpoint: sdkOutpoint(outpoint),
			IssuanceID:     issuance,
		}},
	}
	client := &fakeOnboardingProofClient{
		transfers: []*tapsdk.AssetTransfer{
			transfer,
		},
	}

	_, _, err := ExportOnboardedProofs(t.Context(), client, outpoint)
	require.ErrorIs(t, err, ErrOnboardedProofPending)
	require.Empty(t, client.exported)

	transfer.AnchorTxBlockHash = [32]byte{1}
	transfer.AnchorTxBlockHeight = 120
	proofs, height, err := ExportOnboardedProofs(
		t.Context(), client, outpoint,
	)
	require.NoError(t, err)
	require.Len(t, proofs, 1)
	require.NotEmpty(t, proofs[0].ProofFile)
	require.EqualValues(t, 120, height)
	require.Equal(
		t, []tapsdk.Outpoint{sdkOutpoint(outpoint)}, client.exported,
	)

	_, _, err = ExportOnboardedProofs(
		t.Context(), client, wire.OutPoint{
			Hash: chainhash.Hash{8},
		},
	)
	require.ErrorContains(t, err, "no asset transfer creates")
}

// TestSelectOnboardingProofsUniquePedersenAndIssuanceCap verifies that:
//  1. UniquePedersen change from an earlier multi-issuance deposit is
//     selectable for the next deposit, while hidden non-spendable siblings
//     still exclude an anchor.
//  2. Selecting across more than MaxTransitionInputs distinct issuances fails
//     with ErrTooManyTransitionInputs before publishing.
//  3. A clean single-issuance pool is preferred over a fragmented issuance
//     that would otherwise exhaust per-issuance inputs.
func TestSelectOnboardingProofsUniquePedersenAndIssuanceCap(t *testing.T) {
	t.Parallel()

	group := tapsdk.AssetRefFromGroupKey(tapsdk.PubKey{0x02, 0xaa})

	t.Run("unique pedersen change is selectable", func(t *testing.T) {
		op := tapsdk.Outpoint{Txid: [32]byte{0x41}, Index: 0}
		burnOp := tapsdk.Outpoint{Txid: [32]byte{0x42}, Index: 0}
		changeAsset := &tapsdk.AssetRecord{
			AssetRef: group,
			Amount:   50,
			Genesis: tapsdk.IssuanceGenesis{
				IssuanceID: tapsdk.AssetID{
					2,
				},
			},
			ScriptKey: tapsdk.ScriptKey{
				PubKey: tapsdk.PubKey{
					0x02,
					0x11,
				},
			},
		}
		burnAsset := &tapsdk.AssetRecord{
			AssetRef: group,
			Amount:   500,
			Genesis: tapsdk.IssuanceGenesis{
				IssuanceID: tapsdk.AssetID{
					3,
				},
			},
			ScriptKey: tapsdk.ScriptKey{
				PubKey: tapsdk.PubKey{
					0x02,
					0x12,
				},
			},
		}
		client := &fakeOnboardingProofClient{
			utxos: map[string]*tapsdk.ManagedUtxo{},
			unique: map[string]*tapsdk.ManagedUtxo{
				"change": {
					OutPoint: op,
					Assets: []*tapsdk.AssetRecord{
						changeAsset,
					},
				},
				"with-burn": {
					OutPoint: burnOp,
					Assets: []*tapsdk.AssetRecord{
						burnAsset,
					},
				},
			},
			hidden: map[tapsdk.Outpoint][]*tapsdk.AssetRecord{
				burnOp: {{
					AssetRef: group,
					Amount:   1,
				}},
			},
		}

		proofs, err := SelectOnboardingProofs(
			t.Context(), client, group.String(), 50,
		)
		require.NoError(t, err)
		require.Len(t, proofs, 1)
		require.Equal(t, []tapsdk.Outpoint{op}, client.exported)

		// Requesting 100 units must fail rather than selecting burnOp,
		// which has a hidden non-spendable sibling.
		_, err = SelectOnboardingProofs(
			t.Context(), client, group.String(), 100,
		)
		require.ErrorContains(t, err, "holds at most 50 units")
	})

	t.Run(
		"rejects more than MaxTransitionInputs issuances",
		func(t *testing.T) {
			utxos := make(map[string]*tapsdk.ManagedUtxo)
			for i := range MaxTransitionInputs + 1 {
				op := tapsdk.Outpoint{
					Txid: [32]byte{
						byte(i + 1),
					},
				}
				rec := &tapsdk.AssetRecord{
					AssetRef: group,
					Amount:   10,
					Genesis: tapsdk.IssuanceGenesis{
						IssuanceID: tapsdk.AssetID{
							byte(i + 1),
						},
					},
					ScriptKey: tapsdk.ScriptKey{
						PubKey: tapsdk.PubKey{
							0x02, byte(i + 1),
						},
					},
				}
				utxos[fmt.Sprintf("u-%d", i)] =
					&tapsdk.ManagedUtxo{
						OutPoint: op,
						Assets: []*tapsdk.AssetRecord{
							rec,
						},
					}
			}
			client := &fakeOnboardingProofClient{utxos: utxos}
			_, err := SelectOnboardingProofs(
				t.Context(), client, group.String(),
				uint64(MaxTransitionInputs+1)*10,
			)
			require.ErrorIs(t, err, ErrTooManyTransitionInputs)
		},
	)

	t.Run("prefers clean single-issuance pool", func(t *testing.T) {
		// Issuance 1 has one larger anchor (1,000) that cannot cover
		// 1,200 alone; issuance 2 has two 600-unit anchors that cover
		// 1,200 cleanly in one issuance. Without single-issuance
		// preference, greedy largest-first would mix issuance 1 + 2.
		opIss1 := tapsdk.Outpoint{Txid: [32]byte{0x10, 1}, Index: 0}
		opIss2A := tapsdk.Outpoint{Txid: [32]byte{0x20, 1}, Index: 0}
		opIss2B := tapsdk.Outpoint{Txid: [32]byte{0x20, 2}, Index: 0}
		mkUtxo := func(op tapsdk.Outpoint, amt uint64, iss,
			key byte) *tapsdk.ManagedUtxo {

			return &tapsdk.ManagedUtxo{
				OutPoint: op,
				Assets: []*tapsdk.AssetRecord{{
					AssetRef: group,
					Amount:   amt,
					Genesis: tapsdk.IssuanceGenesis{
						IssuanceID: tapsdk.AssetID{
							iss,
						},
					},
					ScriptKey: tapsdk.ScriptKey{
						PubKey: tapsdk.PubKey{
							0x02,
							key,
						},
					},
				}},
			}
		}
		client := &fakeOnboardingProofClient{
			utxos: map[string]*tapsdk.ManagedUtxo{
				"iss1":  mkUtxo(opIss1, 1_000, 1, 1),
				"iss2a": mkUtxo(opIss2A, 600, 2, 2),
				"iss2b": mkUtxo(opIss2B, 600, 2, 3),
			},
		}
		proofs, err := SelectOnboardingProofs(
			t.Context(), client, group.String(), 1_200,
		)
		require.NoError(t, err)
		require.Len(t, proofs, 2)
		require.ElementsMatch(
			t, []tapsdk.Outpoint{opIss2A, opIss2B}, client.exported,
		)
	})
}
