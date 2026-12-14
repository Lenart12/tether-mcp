package protocol

import (
	"crypto/tls"
	"net/http"
	"time"
)

// DefaultTLSConfig returns a TLS 1.3 client configuration prioritizing ML-KEM hybrid key exchange.
func DefaultTLSConfig() *tls.Config {
	return &tls.Config{
		MinVersion: tls.VersionTLS13,
		CurvePreferences: []tls.CurveID{
			tls.SecP384r1MLKEM1024,
			tls.X25519MLKEM768,
			tls.SecP256r1MLKEM768,
			tls.CurveP384,
			tls.X25519,
		},
	}
}

// NewHTTPClient returns an http.Client using DefaultTLSConfig on a cloned default transport.
func NewHTTPClient(timeout time.Duration) *http.Client {
	tr := http.DefaultTransport.(*http.Transport).Clone()
	tr.TLSClientConfig = DefaultTLSConfig()
	return &http.Client{
		Timeout:   timeout,
		Transport: tr,
	}
}
