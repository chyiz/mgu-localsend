package main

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
	"fmt"
	"math/big"
	"os"
	"path/filepath"
	"strings"
	"time"

	lgcrypto "github.com/bethropolis/localgo/pkg/crypto"
)

// Word lists for generating friendly LocalSend-style random device names
// (e.g. "Silver Mango", "Calm Cedar") without requiring rotary-wheel typing.
var aliasAdjectives = []string{
	"Amber", "Bright", "Calm", "Clean", "Clear", "Cool", "Crisp", "Fair",
	"Fast", "Fresh", "Gentle", "Golden", "Grand", "Green", "Happy", "Keen",
	"Kind", "Light", "Lively", "Lucky", "Mellow", "Misty", "Noble", "Prime",
	"Pure", "Quick", "Quiet", "Rapid", "Ready", "Royal", "Sharp", "Silent",
	"Silver", "Sleek", "Smart", "Smooth", "Solid", "Steady", "Sunny", "Swift",
}

var aliasNouns = []string{
	"Acorn", "Almond", "Apple", "Apricot", "Aspen", "Bamboo", "Berry", "Birch",
	"Cedar", "Cherry", "Citrus", "Clover", "Comet", "Coral", "Falcon", "Fern",
	"Fig", "Finch", "Harbor", "Hazel", "Kiwi", "Laurel", "Lemon", "Linden",
	"Lotus", "Mango", "Maple", "Melon", "Olive", "Orange", "Orchid", "Peach",
	"Pear", "Pebble", "Pine", "Plum", "River", "Spruce", "Summit", "Willow",
}

// GenerateRandomAlias creates a random two-word LocalSend-style device name.
func GenerateRandomAlias() string {
	adj := aliasAdjectives[randIndex(len(aliasAdjectives))]
	noun := aliasNouns[randIndex(len(aliasNouns))]
	return adj + " " + noun
}

func randIndex(n int) int {
	if n <= 1 {
		return 0
	}
	max := big.NewInt(int64(n))
	v, err := rand.Int(rand.Reader, max)
	if err != nil {
		return int(time.Now().UnixNano() % int64(n))
	}
	return int(v.Int64())
}

// Identity holds the persistent self-signed TLS keypair and uppercase SHA-256 fingerprint
// required by LocalSend v2.1/v2.2 (used as both server cert and mTLS client cert).
type Identity struct {
	TLSCert     tls.Certificate
	CertDER     []byte
	CertPEM     string
	KeyPEM      string
	Fingerprint string // 64-char uppercase hex SHA-256 of DER cert
}

// SecurityContext adapts Identity into localgo's StoredSecurityContext.
func (id *Identity) SecurityContext() *lgcrypto.StoredSecurityContext {
	return &lgcrypto.StoredSecurityContext{
		Certificate:     id.CertPEM,
		PrivateKey:      id.KeyPEM,
		CertificateHash: strings.ToLower(id.Fingerprint),
	}
}

var (
	errIdentityCorrupt = errors.New("corrupt identity")
	errIdentityExpired = errors.New("certificate expired")
)

// LoadOrCreateIdentity loads a persisted ECDSA P-256 cert/key from dir or creates one.
// Regenerates ONLY when files are missing, unparseable, or expired — never on transient I/O or permission errors.
func LoadOrCreateIdentity(dir string) (*Identity, error) {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, fmt.Errorf("create identity dir: %w", err)
	}
	certPath := filepath.Join(dir, "cert.pem")
	keyPath := filepath.Join(dir, "key.pem")

	id, err := loadIdentity(certPath, keyPath)
	if err == nil {
		return id, nil
	}
	if !errors.Is(err, os.ErrNotExist) && !errors.Is(err, errIdentityCorrupt) && !errors.Is(err, errIdentityExpired) {
		return nil, fmt.Errorf("load identity: %w", err)
	}
	if !errors.Is(err, os.ErrNotExist) {
		dlog.Warnf("regenerating TLS identity (%v)", err)
	}
	return createAndSaveIdentity(certPath, keyPath)
}

func loadIdentity(certPath, keyPath string) (*Identity, error) {
	certPEM, err := os.ReadFile(certPath)
	if err != nil {
		return nil, err
	}
	keyPEM, err := os.ReadFile(keyPath)
	if err != nil {
		return nil, err
	}
	tlsCert, err := tls.X509KeyPair(certPEM, keyPEM)
	if err != nil {
		return nil, fmt.Errorf("%w: %v", errIdentityCorrupt, err)
	}
	if len(tlsCert.Certificate) == 0 {
		return nil, fmt.Errorf("%w: empty certificate chain", errIdentityCorrupt)
	}
	parsed, err := x509.ParseCertificate(tlsCert.Certificate[0])
	if err != nil {
		return nil, fmt.Errorf("%w: %v", errIdentityCorrupt, err)
	}
	// Regenerate if expired or expiring soon (ignore far-past car clock by checking only NotAfter).
	if time.Now().After(parsed.NotAfter.Add(-24 * time.Hour)) {
		return nil, errIdentityExpired
	}
	tlsCert.Leaf = parsed
	return &Identity{
		TLSCert:     tlsCert,
		CertDER:     tlsCert.Certificate[0],
		CertPEM:     string(certPEM),
		KeyPEM:      string(keyPEM),
		Fingerprint: CertFingerprint(tlsCert.Certificate[0]),
	}, nil
}

func createAndSaveIdentity(certPath, keyPath string) (*Identity, error) {
	priv, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return nil, fmt.Errorf("generate ecdsa key: %w", err)
	}
	serialLimit := new(big.Int).Lsh(big.NewInt(1), 128)
	serial, err := rand.Int(rand.Reader, serialLimit)
	if err != nil {
		return nil, fmt.Errorf("generate serial: %w", err)
	}

	// Car head unit clocks can sometimes boot behind real time; set NotBefore well in the past
	// and NotAfter 10 years ahead so iOS/macOS TLS never rejects the cert for clock skew.
	now := time.Now().UTC()
	notBefore := now.AddDate(-2, 0, 0)
	if notBefore.Year() > 2020 {
		notBefore = time.Date(2020, 1, 1, 0, 0, 0, 0, time.UTC)
	}
	notAfter := now.AddDate(10, 0, 0)
	minNotAfter := time.Date(2036, 1, 1, 0, 0, 0, 0, time.UTC)
	if notAfter.Before(minNotAfter) {
		notAfter = minNotAfter
	}
	tmpl := &x509.Certificate{
		SerialNumber: serial,
		Subject: pkix.Name{
			CommonName: "LocalSend MGU",
		},
		NotBefore:             notBefore,
		NotAfter:              notAfter,
		KeyUsage:              x509.KeyUsageDigitalSignature,
		ExtKeyUsage:           []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth, x509.ExtKeyUsageClientAuth},
		BasicConstraintsValid: true,
	}

	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &priv.PublicKey, priv)
	if err != nil {
		return nil, fmt.Errorf("create certificate: %w", err)
	}
	keyDER, err := x509.MarshalPKCS8PrivateKey(priv)
	if err != nil {
		return nil, fmt.Errorf("marshal private key: %w", err)
	}

	certPEM := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})
	keyPEM := pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: keyDER})

	if err := writeFileAtomic(certPath, certPEM, 0o600); err != nil {
		return nil, fmt.Errorf("write cert: %w", err)
	}
	if err := writeFileAtomic(keyPath, keyPEM, 0o600); err != nil {
		return nil, fmt.Errorf("write key: %w", err)
	}

	tlsCert, err := tls.X509KeyPair(certPEM, keyPEM)
	if err != nil {
		return nil, fmt.Errorf("parse generated keypair: %w", err)
	}
	parsed, _ := x509.ParseCertificate(der)
	tlsCert.Leaf = parsed

	return &Identity{
		TLSCert:     tlsCert,
		CertDER:     der,
		CertPEM:     string(certPEM),
		KeyPEM:      string(keyPEM),
		Fingerprint: CertFingerprint(der),
	}, nil
}

// CertFingerprint computes the uppercase hex SHA-256 fingerprint of a DER certificate.
func CertFingerprint(der []byte) string {
	sum := sha256.Sum256(der)
	return strings.ToUpper(hex.EncodeToString(sum[:]))
}

func writeFileAtomic(path string, data []byte, mode os.FileMode) error {
	tmp := path + ".tmp." + randomID(4)
	f, err := os.OpenFile(tmp, os.O_CREATE|os.O_EXCL|os.O_WRONLY, mode)
	if err != nil {
		return err
	}
	if _, err := f.Write(data); err != nil {
		_ = f.Close()
		_ = os.Remove(tmp)
		return err
	}
	if err := f.Chmod(mode); err != nil {
		_ = f.Close()
		_ = os.Remove(tmp)
		return err
	}
	if err := f.Sync(); err != nil {
		_ = f.Close()
		_ = os.Remove(tmp)
		return err
	}
	if err := f.Close(); err != nil {
		_ = os.Remove(tmp)
		return err
	}
	if err := os.Rename(tmp, path); err != nil {
		_ = os.Remove(tmp)
		return err
	}
	if dirF, derr := os.Open(filepath.Dir(path)); derr == nil {
		_ = dirF.Sync()
		_ = dirF.Close()
	}
	return nil
}
