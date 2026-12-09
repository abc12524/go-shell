// Package tlsconfig：出站 HTTPS 的根证书 / 自签证书配置。
//
// 所有 HTTP 客户端共用同一套规则：
//   - TLS_CA_FILE：自定义 CA（PEM）；相对路径由 config.Load 按 ProjectRoot 解析；
//   - TLS_INSECURE_SKIP_VERIFY=true：跳过证书校验（仅内网自签调试，生产优先用 CA）；
//   - 未配 TLS_CA_FILE 时兼容标准环境变量 SSL_CERT_FILE / REQUESTS_CA_BUNDLE /
//     CURL_CA_BUNDLE（Python requests 的常见写法）。
package tlsconfig

import (
	"crypto/tls"
	"crypto/x509"
	"fmt"
	"net/http"
	"os"
	"strings"

	"go-shell/internal/config"
)

// CAFile 返回实际使用的 CA 文件：显式配置优先，其次标准环境变量。
func CAFile() string {
	if p := strings.TrimSpace(config.TLSCAFile); p != "" {
		return p
	}
	for _, key := range []string{"SSL_CERT_FILE", "REQUESTS_CA_BUNDLE", "CURL_CA_BUNDLE"} {
		if p := strings.TrimSpace(os.Getenv(key)); p != "" {
			return p
		}
	}
	return ""
}

// Config 返回出站 HTTP 客户端使用的 TLS 配置。
// 没有配置自定义 CA、也没开跳过校验时返回 nil，交给 net/http 用系统默认根证书。
func Config() (*tls.Config, error) {
	return ConfigFor(CAFile(), config.TLSInsecureSkipVerify)
}

// ConfigFor 按显式参数构造 TLS 配置（便于测试）。
func ConfigFor(caFile string, insecure bool) (*tls.Config, error) {
	if insecure {
		// 用户显式要求跳过校验；自签证书的兜底开关。
		return &tls.Config{InsecureSkipVerify: true}, nil
	}
	caFile = strings.TrimSpace(caFile)
	if caFile == "" {
		return nil, nil
	}
	pemData, err := os.ReadFile(caFile)
	if err != nil {
		return nil, fmt.Errorf("读取 TLS CA 证书失败（%s）：%w", caFile, err)
	}
	pool, err := x509.SystemCertPool()
	if err != nil || pool == nil {
		pool = x509.NewCertPool()
	}
	if !pool.AppendCertsFromPEM(pemData) {
		return nil, fmt.Errorf("TLS CA 证书不是有效的 PEM：%s", caFile)
	}
	return &tls.Config{RootCAs: pool}, nil
}

// Apply 把出站 TLS 配置装到 transport 上；transport 为空时报错。
func Apply(t *http.Transport) error {
	if t == nil {
		return fmt.Errorf("TLS transport 为空")
	}
	cfg, err := Config()
	if err != nil {
		return err
	}
	if cfg != nil {
		t.TLSClientConfig = cfg
	}
	return nil
}

// Env 把 CA 文件同步给 skill 子进程（Python requests / urllib 都能认）。
// caFile 为空时原样返回 env。
func Env(env []string, caFile string) []string {
	caFile = strings.TrimSpace(caFile)
	if caFile == "" {
		return env
	}
	for _, key := range []string{"SSL_CERT_FILE", "REQUESTS_CA_BUNDLE", "CURL_CA_BUNDLE"} {
		env = setEnv(env, key, caFile)
	}
	return env
}

// setEnv 覆盖或追加键值（与 tools.setEnv 同语义的本地小实现）。
func setEnv(env []string, key, value string) []string {
	prefix := key + "="
	for i, item := range env {
		if strings.HasPrefix(item, prefix) {
			env[i] = prefix + value
			return env
		}
	}
	return append(env, prefix+value)
}
