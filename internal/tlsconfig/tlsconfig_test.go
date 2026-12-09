package tlsconfig

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"math/big"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func writeTestCert(t *testing.T) string {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	tmpl := &x509.Certificate{
		SerialNumber:          big.NewInt(1),
		Subject:               pkix.Name{CommonName: "go-shell-test"},
		NotBefore:             time.Now().Add(-time.Hour),
		NotAfter:              time.Now().Add(time.Hour),
		KeyUsage:              x509.KeyUsageCertSign | x509.KeyUsageDigitalSignature,
		IsCA:                  true,
		BasicConstraintsValid: true,
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(t.TempDir(), "ca.pem")
	data := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})
	if err := os.WriteFile(path, data, 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestConfigForCAFile(t *testing.T) {
	path := writeTestCert(t)
	cfg, err := ConfigFor(path, false)
	if err != nil {
		t.Fatalf("ConfigFor 失败：%v", err)
	}
	if cfg == nil || cfg.RootCAs == nil {
		t.Fatal("带自定义 CA 时应返回 RootCAs")
	}
	if cfg.InsecureSkipVerify {
		t.Fatal("未显式跳过校验时不应设置 InsecureSkipVerify")
	}
}

func TestConfigForInsecure(t *testing.T) {
	cfg, err := ConfigFor("/does/not/exist", true)
	if err != nil {
		t.Fatalf("跳过校验不应读 CA 文件：%v", err)
	}
	if cfg == nil || !cfg.InsecureSkipVerify {
		t.Fatal("insecure=true 应返回 InsecureSkipVerify 配置")
	}
}

func TestConfigForBadPEM(t *testing.T) {
	path := filepath.Join(t.TempDir(), "bad.pem")
	if err := os.WriteFile(path, []byte("not a certificate"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := ConfigFor(path, false); err == nil {
		t.Fatal("非法 PEM 应报错")
	}
}

func TestConfigForEmpty(t *testing.T) {
	cfg, err := ConfigFor("", false)
	if err != nil || cfg != nil {
		t.Fatalf("空 CA 应返回 nil,nil，实际 cfg=%v err=%v", cfg, err)
	}
}

func TestEnv(t *testing.T) {
	env := Env([]string{"SSL_CERT_FILE=old", "PATH=/bin"}, "/tmp/ca.pem")
	want := map[string]string{
		"SSL_CERT_FILE":      "/tmp/ca.pem",
		"REQUESTS_CA_BUNDLE": "/tmp/ca.pem",
		"CURL_CA_BUNDLE":     "/tmp/ca.pem",
		"PATH":               "/bin",
	}
	got := map[string]string{}
	for _, item := range env {
		for i := 0; i < len(item); i++ {
			if item[i] == '=' {
				got[item[:i]] = item[i+1:]
				break
			}
		}
	}
	for k, v := range want {
		if got[k] != v {
			t.Fatalf("env[%s]=%q，期望 %q", k, got[k], v)
		}
	}
}
