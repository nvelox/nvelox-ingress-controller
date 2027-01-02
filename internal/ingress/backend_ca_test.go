package ingress

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"math/big"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func makeTestCA(t *testing.T, cn string, notBefore, notAfter time.Time) (*x509.Certificate, *ecdsa.PrivateKey, []byte) {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	tmpl := &x509.Certificate{
		SerialNumber:          big.NewInt(1),
		Subject:               pkix.Name{CommonName: cn},
		NotBefore:             notBefore,
		NotAfter:              notAfter,
		KeyUsage:              x509.KeyUsageCertSign | x509.KeyUsageCRLSign,
		BasicConstraintsValid: true,
		IsCA:                  true,
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	cert, err := x509.ParseCertificate(der)
	if err != nil {
		t.Fatal(err)
	}
	pemBytes := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})
	return cert, key, pemBytes
}

func makeTestLeaf(t *testing.T, ca *x509.Certificate, caKey *ecdsa.PrivateKey, dnsName string, notBefore, notAfter time.Time) tls.Certificate {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(2),
		Subject:      pkix.Name{CommonName: dnsName},
		DNSNames:     []string{dnsName},
		NotBefore:    notBefore,
		NotAfter:     notAfter,
		KeyUsage:     x509.KeyUsageDigitalSignature,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, ca, &key.PublicKey, caKey)
	if err != nil {
		t.Fatal(err)
	}
	certPEM := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})
	keyDER, err := x509.MarshalECPrivateKey(key)
	if err != nil {
		t.Fatal(err)
	}
	keyPEM := pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: keyDER})
	pair, err := tls.X509KeyPair(certPEM, keyPEM)
	if err != nil {
		t.Fatal(err)
	}
	return pair
}

func TestUsableBackendCA(t *testing.T) {
	now := time.Now()
	_, _, caPEM := makeTestCA(t, "test-ca.example.com", now.Add(-time.Hour), now.Add(time.Hour))
	dir := t.TempDir()

	validPath := filepath.Join(dir, "ca.crt")
	if err := os.WriteFile(validPath, caPEM, 0o600); err != nil {
		t.Fatal(err)
	}
	if got := UsableBackendCA(validPath); got != validPath {
		t.Fatalf("valid CA path = %q, want %q", got, validPath)
	}
	if got := UsableBackendCA(""); got != "" {
		t.Fatalf("empty path = %q, want empty", got)
	}
	if got := UsableBackendCA(filepath.Join(dir, "missing.crt")); got != "" {
		t.Fatalf("missing CA path = %q, want empty", got)
	}
	if got := UsableBackendCA(dir); got != "" {
		t.Fatalf("directory path = %q, want empty", got)
	}
	badPath := filepath.Join(dir, "bad.crt")
	if err := os.WriteFile(badPath, []byte("not a certificate"), 0o600); err != nil {
		t.Fatal(err)
	}
	if got := UsableBackendCA(badPath); got != "" {
		t.Fatalf("malformed PEM path = %q, want empty", got)
	}
}

func TestBackendTLSVerificationCases(t *testing.T) {
	now := time.Now()
	ca, caKey, caPEM := makeTestCA(t, "ca.example.com", now.Add(-time.Hour), now.Add(time.Hour))
	otherCA, otherCAKey, _ := makeTestCA(t, "other-ca.example.com", now.Add(-time.Hour), now.Add(time.Hour))
	expiredCA, expiredCAKey, expiredCAPEM := makeTestCA(t, "expired-ca.example.com", now.Add(-2*time.Hour), now.Add(-time.Hour))

	poolFrom := func(pemData []byte) *x509.CertPool {
		p := x509.NewCertPool()
		if !p.AppendCertsFromPEM(pemData) {
			t.Fatal("failed to load CA PEM")
		}
		return p
	}

	dial := func(leaf tls.Certificate, rootPEM []byte, serverName string) error {
		srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(http.StatusOK)
		}))
		srv.TLS = &tls.Config{Certificates: []tls.Certificate{leaf}}
		srv.StartTLS()
		defer srv.Close()

		tc := &tls.Config{ServerName: serverName}
		if len(rootPEM) > 0 {
			tc.RootCAs = poolFrom(rootPEM)
		}
		client := &http.Client{Transport: &http.Transport{TLSClientConfig: tc}}
		resp, err := client.Get(srv.URL)
		if err != nil {
			return err
		}
		resp.Body.Close()
		return nil
	}

	validLeaf := makeTestLeaf(t, ca, caKey, "app.example.com", now.Add(-time.Hour), now.Add(time.Hour))
	if err := dial(validLeaf, caPEM, "app.example.com"); err != nil {
		t.Fatalf("valid cert + matching CA + matching server name failed: %v", err)
	}
	if err := dial(validLeaf, caPEM, "other.example.com"); err == nil {
		t.Fatal("expected refusal for mismatched server name")
	}
	if err := dial(validLeaf, nil, "app.example.com"); err == nil {
		t.Fatal("expected refusal when private CA is omitted and system roots are used")
	}

	wrongSignerLeaf := makeTestLeaf(t, otherCA, otherCAKey, "app.example.com", now.Add(-time.Hour), now.Add(time.Hour))
	if err := dial(wrongSignerLeaf, caPEM, "app.example.com"); err == nil {
		t.Fatal("expected refusal for certificate signed by another CA")
	}

	expiredLeaf := makeTestLeaf(t, ca, caKey, "app.example.com", now.Add(-2*time.Hour), now.Add(-time.Minute))
	if err := dial(expiredLeaf, caPEM, "app.example.com"); err == nil {
		t.Fatal("expected refusal for expired leaf certificate")
	}

	leafUnderExpiredCA := makeTestLeaf(t, expiredCA, expiredCAKey, "app.example.com", now.Add(-time.Hour), now.Add(time.Hour))
	if err := dial(leafUnderExpiredCA, expiredCAPEM, "app.example.com"); err == nil {
		t.Fatal("expected refusal for expired CA certificate")
	}
}
