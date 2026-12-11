package driver

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"io"
	"math/big"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/seaweedfs/seaweedfs/weed/pb"
	"github.com/seaweedfs/seaweedfs/weed/security"
	"github.com/seaweedfs/seaweedfs/weed/util"
)

// newTestVacServer returns an in-memory filer standing in for the VAC HTTP
// API, plus the backing map it stores entries in.
func newTestVacServer(t *testing.T) (*httptest.Server, map[string]string) {
	t.Helper()
	files := map[string]string{}
	mux := http.NewServeMux()
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		switch r.Method {
		case http.MethodPut:
			body, _ := io.ReadAll(r.Body)
			files[r.URL.Path] = string(body)
			w.WriteHeader(http.StatusCreated)
		case http.MethodGet:
			content, ok := files[r.URL.Path]
			if !ok {
				w.WriteHeader(http.StatusNotFound)
				return
			}
			io.WriteString(w, content)
		case http.MethodDelete:
			delete(files, r.URL.Path)
			w.WriteHeader(http.StatusNoContent)
		default:
			w.WriteHeader(http.StatusMethodNotAllowed)
		}
	})
	server := httptest.NewServer(mux)
	t.Cleanup(server.Close)
	return server, files
}

// testStoreFor builds a filerVacStore pointed at the given test server.
func testStoreFor(t *testing.T, server *httptest.Server) *filerVacStore {
	t.Helper()
	addr := strings.TrimPrefix(server.URL, "http://")
	store, err := newFilerVacStore([]pb.ServerAddress{pb.ServerAddress(addr)})
	if err != nil {
		t.Fatalf("newFilerVacStore: %v", err)
	}
	return store
}

func TestVacStoreSchemeNotInferredFromGrpcCA(t *testing.T) {
	t.Setenv("WEED_GRPC_CA", "/does/not/matter")
	t.Setenv("WEED_VAC_USE_TLS", "")
	s, err := newFilerVacStore([]pb.ServerAddress{"filer:8888"})
	if err != nil {
		t.Fatalf("newFilerVacStore: %v", err)
	}
	if s.scheme != "http" {
		t.Fatalf("grpc.ca alone must keep http scheme, got %q", s.scheme)
	}
	if s.client.Transport != nil {
		t.Fatal("expected no custom TLS transport with vac.use_tls unset")
	}
}

func TestVacStoreExplicitTlsUsesCa(t *testing.T) {
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusNotFound)
	}))
	defer server.Close()

	caFile := filepath.Join(t.TempDir(), "ca.pem")
	caPEM := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: server.Certificate().Raw})
	if err := os.WriteFile(caFile, caPEM, 0644); err != nil {
		t.Fatal(err)
	}
	addr := strings.TrimPrefix(server.URL, "https://")

	for _, tc := range []struct {
		name   string
		vacCA  string
		grpcCA string
	}{
		{"vac.ca", caFile, ""},
		{"grpc.ca fallback", "", caFile},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("WEED_VAC_USE_TLS", "true")
			t.Setenv("WEED_VAC_CA", tc.vacCA)
			t.Setenv("WEED_GRPC_CA", tc.grpcCA)
			s, err := newFilerVacStore([]pb.ServerAddress{pb.ServerAddress(addr)})
			if err != nil {
				t.Fatalf("newFilerVacStore: %v", err)
			}
			if s.scheme != "https" {
				t.Fatalf("vac.use_tls=true must use https, got %q", s.scheme)
			}
			if _, err := s.Read(context.Background(), "/buckets/pvc-abc"); err != nil {
				t.Fatalf("request through configured CA: %v", err)
			}
		})
	}
}

func TestVacStoreUnusableCaFails(t *testing.T) {
	badPEM := filepath.Join(t.TempDir(), "ca.pem")
	if err := os.WriteFile(badPEM, []byte("not a pem"), 0644); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name  string
		vacCA string
	}{
		{"missing file", "/does/not/exist"},
		{"malformed pem", badPEM},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("WEED_VAC_USE_TLS", "true")
			t.Setenv("WEED_VAC_CA", tc.vacCA)
			t.Setenv("WEED_GRPC_CA", "")
			if _, err := newFilerVacStore([]pb.ServerAddress{"filer:8888"}); err == nil {
				t.Fatal("expected configuration error for unusable vac.ca")
			}
		})
	}
}

// writeClientCertificate issues a client certificate signed by a fresh CA
// and writes the pair as PEM files, returning their paths and the CA.
func writeClientCertificate(t *testing.T) (certFile, keyFile string, ca *x509.Certificate) {
	t.Helper()
	caKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	caTemplate := &x509.Certificate{
		SerialNumber:          big.NewInt(1),
		Subject:               pkix.Name{CommonName: "vac test ca"},
		NotBefore:             time.Now().Add(-time.Hour),
		NotAfter:              time.Now().Add(time.Hour),
		IsCA:                  true,
		KeyUsage:              x509.KeyUsageCertSign,
		BasicConstraintsValid: true,
	}
	caDER, err := x509.CreateCertificate(rand.Reader, caTemplate, caTemplate, &caKey.PublicKey, caKey)
	if err != nil {
		t.Fatal(err)
	}
	if ca, err = x509.ParseCertificate(caDER); err != nil {
		t.Fatal(err)
	}
	clientKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	clientDER, err := x509.CreateCertificate(rand.Reader, &x509.Certificate{
		SerialNumber: big.NewInt(2),
		Subject:      pkix.Name{CommonName: "csi"},
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().Add(time.Hour),
		KeyUsage:     x509.KeyUsageDigitalSignature,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth},
	}, ca, &clientKey.PublicKey, caKey)
	if err != nil {
		t.Fatal(err)
	}
	keyDER, err := x509.MarshalPKCS8PrivateKey(clientKey)
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	certFile, keyFile = filepath.Join(dir, "client.crt"), filepath.Join(dir, "client.key")
	if err := os.WriteFile(certFile, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: clientDER}), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(keyFile, pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: keyDER}), 0600); err != nil {
		t.Fatal(err)
	}
	return certFile, keyFile, ca
}

// A filer whose HTTP port requires client certificates accepts the VAC store
// once [https.client] names a certificate its CA trusts.
func TestVacStorePresentsHttpsClientCertificate(t *testing.T) {
	certFile, keyFile, ca := writeClientCertificate(t)
	clientCAs := x509.NewCertPool()
	clientCAs.AddCert(ca)
	server := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusNotFound)
	}))
	server.TLS = &tls.Config{ClientAuth: tls.RequireAndVerifyClientCert, ClientCAs: clientCAs}
	server.StartTLS()
	defer server.Close()

	caFile := filepath.Join(t.TempDir(), "ca.pem")
	if err := os.WriteFile(caFile, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: server.Certificate().Raw}), 0644); err != nil {
		t.Fatal(err)
	}
	addr := pb.ServerAddress(strings.TrimPrefix(server.URL, "https://"))
	t.Setenv("WEED_VAC_USE_TLS", "true")
	t.Setenv("WEED_VAC_CA", caFile)
	t.Setenv("WEED_GRPC_CA", "")

	t.Run("without client certificate", func(t *testing.T) {
		t.Setenv("WEED_HTTPS_CLIENT_CERT", "")
		t.Setenv("WEED_HTTPS_CLIENT_KEY", "")
		s, err := newFilerVacStore([]pb.ServerAddress{addr})
		if err != nil {
			t.Fatalf("newFilerVacStore: %v", err)
		}
		if _, err := s.Read(context.Background(), "/buckets/pvc-abc"); err == nil {
			t.Fatal("expected the handshake to fail without a client certificate")
		}
	})
	t.Run("with client certificate", func(t *testing.T) {
		t.Setenv("WEED_HTTPS_CLIENT_CERT", certFile)
		t.Setenv("WEED_HTTPS_CLIENT_KEY", keyFile)
		s, err := newFilerVacStore([]pb.ServerAddress{addr})
		if err != nil {
			t.Fatalf("newFilerVacStore: %v", err)
		}
		if _, err := s.Read(context.Background(), "/buckets/pvc-abc"); err != nil {
			t.Fatalf("request with client certificate: %v", err)
		}
	})
}

func TestVacStoreUnusableClientCertificateFails(t *testing.T) {
	certFile, keyFile, _ := writeClientCertificate(t)
	_, otherKeyFile, _ := writeClientCertificate(t)
	for _, tc := range []struct {
		name, cert, key string
	}{
		{"cert without key", certFile, ""},
		{"key without cert", "", keyFile},
		{"missing files", "/does/not/exist.crt", "/does/not/exist.key"},
		{"key file without a key", certFile, certFile},
		{"key of another certificate", certFile, otherKeyFile},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("WEED_VAC_USE_TLS", "true")
			t.Setenv("WEED_VAC_CA", "")
			t.Setenv("WEED_GRPC_CA", "")
			t.Setenv("WEED_HTTPS_CLIENT_CERT", tc.cert)
			t.Setenv("WEED_HTTPS_CLIENT_KEY", tc.key)
			if _, err := newFilerVacStore([]pb.ServerAddress{"filer:8888"}); err == nil {
				t.Fatal("expected configuration error for unusable https.client certificate")
			}
		})
	}
}

func TestFilerVacStore_RoundTrip(t *testing.T) {
	server, files := newTestVacServer(t)
	store := testStoreFor(t, server)
	ctx := context.Background()

	params, err := store.Read(ctx, "/buckets/pvc-abc")
	if err != nil || params != nil {
		t.Fatalf("expected nil,nil for unknown volume, got %v, %v", params, err)
	}

	if err := store.Write(ctx, "/buckets/pvc-abc", map[string]string{"diskType": "ssd"}); err != nil {
		t.Fatalf("write: %v", err)
	}
	for p := range files {
		if !strings.HasPrefix(p, vacRootDir+"/") || strings.Count(strings.TrimPrefix(p, vacRootDir+"/"), "/") != 0 {
			t.Fatalf("sidecar path not a single element: %q", p)
		}
	}

	params, err = store.Read(ctx, "/buckets/pvc-abc")
	if err != nil {
		t.Fatalf("read: %v", err)
	}
	if params["diskType"] != "ssd" {
		t.Fatalf("roundtrip lost parameters: %v", params)
	}

	if err := store.Delete(ctx, "/buckets/pvc-abc"); err != nil {
		t.Fatalf("delete: %v", err)
	}
	if len(files) != 0 {
		t.Fatalf("delete left entries: %v", files)
	}
}

func TestFilerVacStore_CorruptEntry(t *testing.T) {
	server, files := newTestVacServer(t)
	files[vacPath("/buckets/pvc-abc")] = "{not json"
	store := testStoreFor(t, server)

	if _, err := store.Read(context.Background(), "/buckets/pvc-abc"); err == nil {
		t.Fatal("expected error for corrupt entry")
	}
}

func TestMergePersistedVolumeAttributes(t *testing.T) {
	context := map[string]string{"diskType": "", "collection": "keep-me", "concurrentReaders": "128"}
	mergePersistedVolumeAttributes(context, map[string]string{
		"diskType":          "ssd",
		"concurrentReaders": "64",
		"collection":        "evil",
		"path":              "/elsewhere",
	})
	if context["diskType"] != "ssd" || context["concurrentReaders"] != "64" {
		t.Fatalf("mutable parameters not applied: %v", context)
	}
	if context["collection"] != "keep-me" || context["path"] != "" {
		t.Fatalf("structural parameter smuggled in: %v", context)
	}
}

func TestVacPathEscapesSlashes(t *testing.T) {
	p := vacPath("/buckets/pvc-e7bddf47")
	if !strings.HasPrefix(p, vacRootDir+"/") {
		t.Fatalf("path outside vac root: %q", p)
	}
	if strings.Contains(strings.TrimPrefix(p, vacRootDir+"/"), "/") {
		t.Fatalf("volume id not escaped to a single element: %q", p)
	}
}

func TestVacPathIsCollisionFree(t *testing.T) {
	if vacPath("/buckets/a_b") == vacPath("/buckets/a/b") {
		t.Fatal("distinct volume IDs with underscores vs slashes must not collide")
	}
	if vacPath("../escape") == vacPath("/.csi/vac/anything") {
		t.Fatal("path traversal must not match a real VAC path")
	}
}

func TestFilerVacStoreReadNoFilers(t *testing.T) {
	store, err := newFilerVacStore(nil)
	if err != nil {
		t.Fatalf("newFilerVacStore: %v", err)
	}
	params, err := store.Read(context.Background(), "/buckets/pvc-abc")
	if err != nil || params != nil {
		t.Fatalf("expected nil,nil with no filers, got %v, %v", params, err)
	}
}

// setFilerJwtKeys swaps the viper filer signing keys for the test and
// restores the previous values afterwards.
func setFilerJwtKeys(t *testing.T, writeKey, readKey string) {
	t.Helper()
	v := util.GetViper()
	oldWrite, oldRead := v.GetString("jwt.filer_signing.key"), v.GetString("jwt.filer_signing.read.key")
	v.Set("jwt.filer_signing.key", writeKey)
	v.Set("jwt.filer_signing.read.key", readKey)
	t.Cleanup(func() {
		v.Set("jwt.filer_signing.key", oldWrite)
		v.Set("jwt.filer_signing.read.key", oldRead)
	})
}

// Requests must carry a filer JWT minted from the filer_signing keys: the
// read key for GET/HEAD, the write key for everything else.
func TestFilerVacStoreSignsRequests(t *testing.T) {
	const (
		writeKey = "write-signing-key"
		readKey  = "read-signing-key"
	)

	check := func(r *http.Request, key string) bool {
		tokenStr := strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
		token, err := security.DecodeJwt(security.SigningKey(key), security.EncodedJwt(tokenStr), &security.SeaweedFilerClaims{})
		return err == nil && token.Valid
	}
	mux := http.NewServeMux()
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		key := writeKey
		if r.Method == http.MethodGet || r.Method == http.MethodHead {
			key = readKey
		}
		if !check(r, key) {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		switch r.Method {
		case http.MethodPut:
			io.ReadAll(r.Body)
			w.WriteHeader(http.StatusCreated)
		case http.MethodGet:
			io.WriteString(w, `{"parameters":{"disk":"ssd"}}`)
		default:
			w.WriteHeader(http.StatusNoContent)
		}
	})
	server := httptest.NewServer(mux)
	defer server.Close()

	setFilerJwtKeys(t, writeKey, readKey)
	t.Setenv("WEED_VAC_USE_TLS", "")

	store := testStoreFor(t, server)
	if err := store.Write(context.Background(), "/buckets/pvc-abc", map[string]string{"disk": "ssd"}); err != nil {
		t.Fatalf("Write with signed request: %v", err)
	}
	params, err := store.Read(context.Background(), "/buckets/pvc-abc")
	if err != nil {
		t.Fatalf("Read with signed request: %v", err)
	}
	if params["disk"] != "ssd" {
		t.Fatalf("unexpected params: %v", params)
	}
	if err := store.Delete(context.Background(), "/buckets/pvc-abc"); err != nil {
		t.Fatalf("Delete with signed request: %v", err)
	}
}

// A same-host HTTPS-to-HTTP redirect would make the Go client resend the
// Authorization header in cleartext, so the store refuses to follow it.
func TestFilerVacStoreRejectsTlsDowngradeRedirect(t *testing.T) {
	httpHits := 0
	plain := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		httpHits++
		w.WriteHeader(http.StatusOK)
	}))
	defer plain.Close()

	tlsServer := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, plain.URL+r.URL.Path, http.StatusTemporaryRedirect)
	}))
	defer tlsServer.Close()

	caFile := filepath.Join(t.TempDir(), "ca.pem")
	caPEM := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: tlsServer.Certificate().Raw})
	if err := os.WriteFile(caFile, caPEM, 0644); err != nil {
		t.Fatal(err)
	}
	setFilerJwtKeys(t, "write-key", "read-key")
	t.Setenv("WEED_VAC_USE_TLS", "true")
	t.Setenv("WEED_VAC_CA", caFile)
	t.Setenv("WEED_GRPC_CA", "")

	addr := strings.TrimPrefix(tlsServer.URL, "https://")
	store, err := newFilerVacStore([]pb.ServerAddress{pb.ServerAddress(addr)})
	if err != nil {
		t.Fatalf("newFilerVacStore: %v", err)
	}
	if _, err := store.Read(context.Background(), "/buckets/pvc-abc"); err == nil {
		t.Fatal("expected the credential-bearing downgrade redirect to be refused")
	}
	if httpHits != 0 {
		t.Fatal("plain-HTTP endpoint received the redirected request")
	}
}

// With no signing keys configured no Authorization header is sent.
func TestFilerVacStoreNoKeysNoAuthHeader(t *testing.T) {
	setFilerJwtKeys(t, "", "")

	var sawAuth bool
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "" {
			sawAuth = true
		}
		w.WriteHeader(http.StatusNotFound)
	}))
	defer server.Close()

	store := testStoreFor(t, server)
	if _, err := store.Read(context.Background(), "/buckets/pvc-abc"); err != nil {
		t.Fatalf("Read: %v", err)
	}
	if sawAuth {
		t.Fatal("Authorization header sent despite empty signing keys")
	}
}
