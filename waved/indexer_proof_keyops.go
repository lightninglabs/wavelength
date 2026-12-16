package waved

import (
	"context"
	"database/sql"
	"errors"
	"fmt"

	"github.com/btcsuite/btcd/btcec/v2"
	"github.com/lightninglabs/wavelength/indexer"
	"github.com/lightningnetwork/lnd/keychain"
)

// indexerProofSignerFactory returns the signer factory for the active proof
// key backend.
func (s *Server) indexerProofSignerFactory() (OORReceiveScriptSignerFactory,
	error) {

	if s.proofKeyBackend == nil {
		return nil, fmt.Errorf("wallet backend not initialized")
	}

	return s.proofKeyBackend.ProofSigner, nil
}

// IndexerProofKey derives the fixed wallet key identified by loc and returns a
// signer that can produce indexer proof signatures for that key under the
// active wallet backend.
func (s *Server) IndexerProofKey(ctx context.Context, loc keychain.KeyLocator) (
	*keychain.KeyDescriptor, indexer.SchnorrSigner, error) {

	if s.proofKeyBackend == nil {
		return nil, nil, fmt.Errorf("wallet backend not initialized")
	}

	keyDesc, err := s.proofKeyBackend.DeriveKey(ctx, loc)
	if err != nil {
		return nil, nil, err
	}

	return keyDesc, s.proofKeyBackend.ProofSigner(*keyDesc), nil
}

// indexerProofNextKeyOps returns fresh-key derivation and signer-factory hooks
// for the active wallet backend. Seed recovery derives keys by locator,
// which does not advance the backend's next-key cursor. Skip destinations
// already owned by the wallet instead of repurposing them for a new request.
func (s *Server) indexerProofNextKeyOps(store ownedReceiveScriptLookup,
	operatorKey *btcec.PublicKey, exitDelay uint32) (
	DeriveDefaultOORReceiveKeyFunc, OORReceiveScriptSignerFactory, error) {

	if s.proofKeyBackend == nil {
		return nil, nil, fmt.Errorf("wallet backend not initialized")
	}

	deriveNextKey := func(ctx context.Context) (*keychain.KeyDescriptor,
		error) {

		var previous *keychain.KeyDescriptor
		for {
			if err := ctx.Err(); err != nil {
				return nil, err
			}

			key, err := s.proofKeyBackend.DeriveNextKey(
				ctx, oorReceiveKeyFamily,
			)
			if err != nil {
				return nil, err
			}
			if key == nil || key.PubKey == nil {
				return nil, fmt.Errorf("missing OOR receive " +
					"key")
			}
			if previous != nil && key.Index <= previous.Index {
				return nil, fmt.Errorf("OOR receive key " +
					"index did not advance")
			}

			script, err := BuildPubKeyVTXOReceiveScript(
				key.PubKey, operatorKey, exitDelay,
			)
			if err != nil {
				return nil, err
			}

			_, err = store.LookupOwnedReceiveScript(ctx, script)
			switch {
			case errors.Is(err, sql.ErrNoRows):
				return key, nil

			case err != nil:
				return nil, fmt.Errorf("look up OOR receive "+
					"script: %w", err)
			}

			previous = key
		}
	}

	return deriveNextKey, s.proofKeyBackend.ProofSigner, nil
}
