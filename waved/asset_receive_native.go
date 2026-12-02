//go:build !js || !wasm

package waved

import (
	"crypto/tls"
	"crypto/x509"
	"fmt"
	"os"

	"github.com/lightninglabs/tap-sdk/embedded"
	"github.com/lightninglabs/tap-sdk/embedded/courier"
	"github.com/lightninglabs/wavelength/db"
)

// assetReceiveConfig returns what the asset engine needs to create Taproot
// Asset addresses and to receive at them: the address store, the wallet's
// keys and a dialer of proof couriers over gRPC. A daemon with no courier
// configured still gets it, so it keeps receiving at the addresses an
// earlier configuration created.
func (s *Server) assetReceiveConfig(store *db.AssetEngineStore,
	keys *assetKeyRing) (*embedded.ReceiveConfig, error) {

	defaultCourier, err := s.cfg.Assets.Courier.addr()
	if err != nil {
		return nil, err
	}
	dial, err := s.assetCourierDialer()
	if err != nil {
		return nil, err
	}

	return &embedded.ReceiveConfig{
		Store:          store,
		Keys:           keys,
		Dial:           dial,
		DefaultCourier: defaultCourier,
	}, nil
}

// assetSendConfig returns what the asset engine needs to deliver proofs to
// external Taproot Asset V2 addresses during unilateral claims: a dialer of
// the proof couriers the addresses name. No host anchor wallet is wired,
// because the daemon does not act as a plain L1 Taproot Asset wallet.
func (s *Server) assetSendConfig() (*embedded.SendConfig, error) {
	dial, err := s.assetCourierDialer()
	if err != nil {
		return nil, err
	}

	return &embedded.SendConfig{
		Dial: dial,
	}, nil
}

// assetCourierDialer returns a dialer of proof couriers over gRPC, which
// reaches a courier listed in assets.courier.endpoints at its target.
func (s *Server) assetCourierDialer() (embedded.CourierDialer, error) {
	overrides, err := s.cfg.Assets.Courier.endpoints()
	if err != nil {
		return nil, err
	}

	endpoints := make(map[string]courier.Endpoint, len(overrides))
	for host, override := range overrides {
		endpoint := courier.Endpoint{Target: override.target}
		if override.tlsCertPath != "" {
			endpoint.TLS, err = courierTLSConfig(
				override.tlsCertPath,
			)
			if err != nil {
				return nil, fmt.Errorf(
					"assets.courier.endpoints: courier "+
						"%q: %w", host, err)
			}
		}
		endpoints[host] = endpoint
	}

	return courier.NewDialer(endpoints), nil
}

// courierTLSConfig returns a TLS configuration that trusts only the
// certificates of a PEM file.
func courierTLSConfig(certPath string) (*tls.Config, error) {
	pem, err := os.ReadFile(certPath) // #nosec G304
	if err != nil {
		return nil, fmt.Errorf("read TLS certificate: %w", err)
	}

	roots := x509.NewCertPool()
	if !roots.AppendCertsFromPEM(pem) {
		return nil, fmt.Errorf("%s holds no PEM certificate", certPath)
	}

	return &tls.Config{
		RootCAs:    roots,
		MinVersion: tls.VersionTLS12,
	}, nil
}
