package hostagent

import (
	"crypto/rand"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/cloudflare/circl/sign/mldsa/mldsa87"

	"github.com/Lenart12/tether-mcp/internal/protocol"
)

type identityFile struct {
	HostID     string `json:"host_id"`
	Algorithm  string `json:"algorithm"`
	PrivateKey string `json:"private_key"` // base64 ML-DSA-87 private key
	PublicKey  string `json:"public_key"`  // base64 ML-DSA-87 public key
}

// Identity holds a persistent ML-DSA-87 keypair and host ID for pairing with tether-broker.
type Identity struct {
	HostID     string
	PublicKey  *mldsa87.PublicKey
	PrivateKey *mldsa87.PrivateKey
}

// LoadOrCreateIdentity loads a persisted ML-DSA-87 identity from path or generates and saves a new one.
func LoadOrCreateIdentity(path string) (*Identity, error) {
	if info, statErr := os.Stat(path); statErr == nil && !info.IsDir() {
		if info.Mode().Perm()&0o077 != 0 {
			_ = os.Chmod(path, 0o600)
		}
		if data, err := os.ReadFile(path); err == nil {
			var f identityFile
			if uErr := json.Unmarshal(data, &f); uErr == nil && f.HostID != "" && f.PrivateKey != "" && f.PublicKey != "" {
				privBytes, pErr := base64.StdEncoding.DecodeString(f.PrivateKey)
				pubBytes, kErr := base64.StdEncoding.DecodeString(f.PublicKey)
				if pErr == nil && kErr == nil && len(privBytes) == mldsa87.PrivateKeySize && len(pubBytes) == mldsa87.PublicKeySize {
					var priv mldsa87.PrivateKey
					var pub mldsa87.PublicKey
					if priv.UnmarshalBinary(privBytes) == nil && pub.UnmarshalBinary(pubBytes) == nil {
						if derivedPub, ok := priv.Public().(*mldsa87.PublicKey); ok && derivedPub.Equal(&pub) {
							return &Identity{
								HostID:     f.HostID,
								PublicKey:  &pub,
								PrivateKey: &priv,
							}, nil
						}
					}
				}
			}
		}
	}

	pub, priv, err := mldsa87.GenerateKey(rand.Reader)
	if err != nil {
		return nil, fmt.Errorf("generate ml-dsa-87 keypair: %w", err)
	}
	hostname, _ := os.Hostname()
	slug := strings.Map(func(r rune) rune {
		if (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') || r == '-' {
			return r
		}
		if r >= 'A' && r <= 'Z' {
			return r + ('a' - 'A')
		}
		return '-'
	}, hostname)
	slug = strings.Trim(slug, "-")
	if slug == "" {
		slug = "desktop"
	}

	rnd := make([]byte, 4)
	_, _ = rand.Read(rnd)
	hostID := fmt.Sprintf("host_%s_%x", slug, rnd)

	f := identityFile{
		HostID:     hostID,
		Algorithm:  "ml-dsa-87",
		PrivateKey: base64.StdEncoding.EncodeToString(priv.Bytes()),
		PublicKey:  base64.StdEncoding.EncodeToString(pub.Bytes()),
	}
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, fmt.Errorf("mkdir identity dir: %w", err)
	}
	raw, err := json.MarshalIndent(f, "", "  ")
	if err != nil {
		return nil, err
	}
	tmp, err := os.CreateTemp(dir, ".identity-*.tmp")
	if err != nil {
		return nil, fmt.Errorf("create temp identity file: %w", err)
	}
	tmpName := tmp.Name()
	if err := tmp.Chmod(0o600); err != nil {
		_ = tmp.Close()
		_ = os.Remove(tmpName)
		return nil, fmt.Errorf("chmod temp identity file: %w", err)
	}
	if _, err := tmp.Write(append(raw, '\n')); err != nil {
		_ = tmp.Close()
		_ = os.Remove(tmpName)
		return nil, fmt.Errorf("write temp identity file: %w", err)
	}
	if err := tmp.Close(); err != nil {
		_ = os.Remove(tmpName)
		return nil, fmt.Errorf("close temp identity file: %w", err)
	}
	if err := os.Rename(tmpName, path); err != nil {
		_ = os.Remove(tmpName)
		return nil, fmt.Errorf("rename identity file: %w", err)
	}
	return &Identity{
		HostID:     hostID,
		PublicKey:  pub,
		PrivateKey: priv,
	}, nil
}

// PublicKeyBase64 encodes the ML-DSA-87 public key for wire transmission.
func (id *Identity) PublicKeyBase64() string {
	return base64.StdEncoding.EncodeToString(id.PublicKey.Bytes())
}

// SignChallenge signs the domain-separated canonical host auth message for a 32-byte hex nonce.
func (id *Identity) SignChallenge(nonceHex string) (string, error) {
	nonceBytes, err := hex.DecodeString(nonceHex)
	if err != nil || len(nonceBytes) != 32 {
		return "", fmt.Errorf("invalid 32-byte challenge nonce hex")
	}
	msg := protocol.HostAuthSigningMessage(nonceHex, id.HostID, id.PublicKeyBase64())
	sig := make([]byte, mldsa87.SignatureSize)
	if err := mldsa87.SignTo(id.PrivateKey, msg, nil, true, sig); err != nil {
		return "", fmt.Errorf("sign challenge: %w", err)
	}
	return base64.StdEncoding.EncodeToString(sig), nil
}
