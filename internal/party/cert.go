package party

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/hex"
	"encoding/pem"
	"errors"
	"math/big"
	"os"
	"path/filepath"
	"strings"
	"time"
)

// GenerateSelfSignedCert creates an ephemeral ECDSA P-256 self-signed X.509
// certificate whose Issuer and Subject DER bytes are identical (required by
// PlayFab Party's DTLS validator) and returns it with its 64-char uppercase
// hex SHA-256 thumbprint.
func GenerateSelfSignedCert() (tls.Certificate, string, error) {
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return tls.Certificate{}, "", err
	}
	serial, err := rand.Int(rand.Reader, new(big.Int).Lsh(big.NewInt(1), 128))
	if err != nil {
		return tls.Certificate{}, "", err
	}
	now := time.Now().UTC()
	name := pkix.Name{CommonName: "openpak-playfab-party"}
	tmpl := &x509.Certificate{
		SerialNumber:          serial,
		Subject:               name,
		Issuer:                name,
		NotBefore:             now.Add(-time.Hour),
		NotAfter:              now.Add(10 * 365 * 24 * time.Hour),
		KeyUsage:              x509.KeyUsageDigitalSignature | x509.KeyUsageKeyEncipherment,
		ExtKeyUsage:           []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		BasicConstraintsValid: true,
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		return tls.Certificate{}, "", err
	}
	leaf, err := x509.ParseCertificate(der)
	if err != nil {
		return tls.Certificate{}, "", err
	}
	sum := sha256.Sum256(der)
	thumb := strings.ToUpper(hex.EncodeToString(sum[:]))
	cert := tls.Certificate{
		Certificate: [][]byte{der},
		PrivateKey:  key,
		Leaf:        leaf,
	}
	return cert, thumb, nil
}

// LoadOrCreateCert loads a persisted self-signed DTLS certificate from dir
// (party-dtls.pem / party-dtls.key), or generates and saves one if absent.
func LoadOrCreateCert(dir string) (tls.Certificate, string, error) {
	if dir == "" {
		return GenerateSelfSignedCert()
	}
	certPath := filepath.Join(dir, "party-dtls.pem")
	keyPath := filepath.Join(dir, "party-dtls.key")
	if cert, thumb, err := loadCert(certPath, keyPath); err == nil {
		return cert, thumb, nil
	}
	cert, thumb, err := GenerateSelfSignedCert()
	if err != nil {
		return tls.Certificate{}, "", err
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return cert, thumb, nil
	}
	keyDER, err := x509.MarshalECPrivateKey(cert.PrivateKey.(*ecdsa.PrivateKey))
	if err != nil {
		return cert, thumb, nil
	}
	certPEM := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: cert.Certificate[0]})
	keyPEM := pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: keyDER})
	_ = os.WriteFile(certPath, certPEM, 0o600)
	_ = os.WriteFile(keyPath, keyPEM, 0o600)
	return cert, thumb, nil
}

func loadCert(certPath, keyPath string) (tls.Certificate, string, error) {
	cert, err := tls.LoadX509KeyPair(certPath, keyPath)
	if err != nil {
		return tls.Certificate{}, "", err
	}
	if len(cert.Certificate) == 0 {
		return tls.Certificate{}, "", errors.New("empty certificate chain")
	}
	leaf, err := x509.ParseCertificate(cert.Certificate[0])
	if err != nil {
		return tls.Certificate{}, "", err
	}
	if string(leaf.RawIssuer) != string(leaf.RawSubject) {
		return tls.Certificate{}, "", errors.New("certificate is not self-signed")
	}
	cert.Leaf = leaf
	sum := sha256.Sum256(cert.Certificate[0])
	return cert, strings.ToUpper(hex.EncodeToString(sum[:])), nil
}
