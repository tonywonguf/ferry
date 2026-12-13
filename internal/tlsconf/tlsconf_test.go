package tlsconf

import (
	"crypto/tls"
	"crypto/x509"
	"os"
	"path/filepath"
	"testing"

	"github.com/tonywonguf/ferry/internal/config"
	"github.com/tonywonguf/ferry/internal/testpki"
)

func TestServerBuilder(t *testing.T) {
	dir := t.TempDir()
	ca := testpki.NewCA(t, dir)
	cert, key := ca.Issue(t, "srv", false)

	tc, err := Server(&config.TLS{CertFile: cert, KeyFile: key})
	if err != nil {
		t.Fatal(err)
	}
	if tc.MinVersion != tls.VersionTLS12 {
		t.Errorf("MinVersion = %x, want TLS 1.2", tc.MinVersion)
	}
	if len(tc.Certificates) != 1 {
		t.Errorf("certificates = %d", len(tc.Certificates))
	}
	if tc.ClientAuth != tls.NoClientCert || tc.ClientCAs != nil {
		t.Error("client auth must be off without client_ca_file")
	}
	if len(tc.NextProtos) != 2 || tc.NextProtos[0] != "h2" || tc.NextProtos[1] != "http/1.1" {
		t.Errorf("NextProtos = %v", tc.NextProtos)
	}

	tc, err = Server(&config.TLS{CertFile: cert, KeyFile: key, ClientCAFile: ca.CAFile})
	if err != nil {
		t.Fatal(err)
	}
	if tc.ClientAuth != tls.RequireAndVerifyClientCert || tc.ClientCAs == nil {
		t.Errorf("mTLS not required: auth=%v", tc.ClientAuth)
	}
}

func TestServerBuilderErrors(t *testing.T) {
	dir := t.TempDir()
	ca := testpki.NewCA(t, dir)
	cert, key := ca.Issue(t, "srv", false)
	junk := filepath.Join(dir, "junk.pem")
	os.WriteFile(junk, []byte("not pem"), 0o600)

	cases := map[string]*config.TLS{
		"nil":          nil,
		"missing cert": {CertFile: filepath.Join(dir, "none.pem"), KeyFile: key},
		"mismatch":     {CertFile: cert, KeyFile: mustOther(t, ca)},
		"junk ca":      {CertFile: cert, KeyFile: key, ClientCAFile: junk},
		"missing ca":   {CertFile: cert, KeyFile: key, ClientCAFile: filepath.Join(dir, "none")},
	}
	for name, c := range cases {
		if _, err := Server(c); err == nil {
			t.Errorf("%s: want error", name)
		}
	}
}

func mustOther(t *testing.T, ca *testpki.CA) string {
	_, key := ca.Issue(t, "other", false)
	return key
}

func TestClientBuilder(t *testing.T) {
	ca := testpki.NewCA(t, t.TempDir())
	tc, err := Client(ca.CAFile, "backend.test")
	if err != nil {
		t.Fatal(err)
	}
	if tc.MinVersion != tls.VersionTLS12 || tc.RootCAs == nil || tc.ServerName != "backend.test" {
		t.Errorf("bad client config %+v", tc)
	}
	if tc, _ := Client("", ""); tc.RootCAs != nil {
		t.Error("empty ca file must use system roots")
	}
	if _, err := Client("/nonexistent", ""); err == nil {
		t.Error("want error for missing ca file")
	}
}

func TestSubject(t *testing.T) {
	if Subject(nil) != "" || Subject(&tls.ConnectionState{}) != "" {
		t.Error("no verified chain must give empty subject")
	}
	ca := testpki.NewCA(t, t.TempDir())
	cs := &tls.ConnectionState{VerifiedChains: [][]*x509.Certificate{{ca.Cert}}}
	if got := Subject(cs); got != "CN=ferry test ca" {
		t.Errorf("Subject = %q", got)
	}
}
