// Package selfupdate：一键更新（-u / --update）。
//
// 流程：查最新 Release → 挑本平台的包 → 下载 → 校验 sha256 → 解压 → 替换当前
// 二进制。Release 源默认是 GitHub latest；内网可把 UPDATE_API 指到自建 Gitea，
// 两种 JSON 都认（GitHub 返回单个对象，Gitea 返回数组，取第一条）。
package selfupdate

import (
	"archive/tar"
	"archive/zip"
	"bytes"
	"compress/gzip"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"runtime/debug"
	"strings"
	"time"

	"go-shell/internal/config"
	"go-shell/internal/tlsconfig"
)

// DefaultAPI 默认 Release API（GitHub 最新 Release）。
// 内网可改成 Gitea：
//
//	UPDATE_API=http://192.168.30.181:3000/api/v1/repos/hollow/go-shell/releases?limit=1
const DefaultAPI = "https://api.github.com/repos/abc12524/go-shell/releases/latest"

const userAgent = "go-shell-selfupdate"

type releaseAsset struct {
	Name string `json:"name"`
	URL  string `json:"browser_download_url"`
	Size int64  `json:"size"`
}

type releaseInfo struct {
	TagName string         `json:"tag_name"`
	Assets  []releaseAsset `json:"assets"`
}

// Run 执行一次自更新：currentVersion 是当前二进制版本（与 Release tag 比对）。
func Run(currentVersion string) error {
	want, err := assetName()
	if err != nil {
		return err
	}

	api := strings.TrimSpace(config.UpdateAPI)
	if api == "" {
		api = DefaultAPI
	}
	fmt.Printf("→ 检查更新：%s\n", api)

	rel, err := fetchRelease(api)
	if err != nil {
		return err
	}
	if rel.TagName == "" {
		return fmt.Errorf("Release 信息里没有 tag_name，无法判断版本")
	}
	if rel.TagName == currentVersion {
		fmt.Printf("已是最新版本 %s，无需更新\n", currentVersion)
		return nil
	}
	fmt.Printf("  当前 %s → 最新 %s\n", currentVersion, rel.TagName)

	var pkg, sums *releaseAsset
	for i := range rel.Assets {
		switch rel.Assets[i].Name {
		case want:
			pkg = &rel.Assets[i]
		case "checksums.txt":
			sums = &rel.Assets[i]
		}
	}
	if pkg == nil {
		return fmt.Errorf("Release %s 的资产里没有本平台的包 %s", rel.TagName, want)
	}

	fmt.Printf("  下载 %s（%.1f MB）\n", pkg.Name, float64(pkg.Size)/(1<<20))
	data, err := get(pkg.URL)
	if err != nil {
		return fmt.Errorf("下载 %s 失败：%w（网络受限连不上 github.com 时，"+
			"可在配置里用 UPDATE_API 指到自建 Gitea 的 release 接口）", pkg.Name, err)
	}
	if sums != nil {
		if err := verify(data, pkg.Name, sums.URL); err != nil {
			return err
		}
		fmt.Println("  sha256 校验通过")
	} else {
		fmt.Println("  警告：Release 里没有 checksums.txt，跳过校验")
	}

	bin, err := extract(data, want)
	if err != nil {
		return fmt.Errorf("解压 %s 失败：%w", pkg.Name, err)
	}

	exe := executablePath()
	if err := replace(exe, bin); err != nil {
		return err
	}
	fmt.Printf("已更新到 %s：%s\n", rel.TagName, exe)
	if runtime.GOOS != "windows" {
		fmt.Println("提示：若由 systemd 管理，需重启服务后生效（如 systemctl restart go-shell）")
	} else {
		fmt.Println("提示：重新打开终端后生效；旧二进制改名为 go-shell.exe.old，下次更新时自动清理")
	}
	return nil
}

// assetName 按当前平台推出 Release 里的资产名（与 release.yml 的矩阵一致）。
func assetName() (string, error) {
	switch runtime.GOOS {
	case "windows":
		if runtime.GOARCH == "amd64" {
			return "go-shell-windows-amd64.zip", nil
		}
	case "linux":
		switch runtime.GOARCH {
		case "amd64":
			return "go-shell-linux-amd64.tar.gz", nil
		case "arm64":
			return "go-shell-linux-arm64.tar.gz", nil
		case "arm":
			// 本项目只发 armv7；GOARM 从构建信息读，读不到按 7 处理
			if goarm := buildSetting("GOARM"); goarm == "" || goarm == "7" {
				return "go-shell-linux-armv7.tar.gz", nil
			}
		}
	}
	return "", fmt.Errorf("没有适合 %s/%s 的发布包（仅提供 linux amd64/arm64/armv7 与 windows amd64）",
		runtime.GOOS, runtime.GOARCH)
}

// buildSetting 从编译期设置里取一项（GOARM 之类运行时拿不到的值）。
func buildSetting(key string) string {
	bi, ok := debug.ReadBuildInfo()
	if !ok {
		return ""
	}
	for _, s := range bi.Settings {
		if s.Key == key {
			return s.Value
		}
	}
	return ""
}

// fetchRelease 兼容两种返回：GitHub 的单个对象与 Gitea 的数组（取第一条）。
func fetchRelease(api string) (*releaseInfo, error) {
	body, err := get(api)
	if err != nil {
		return nil, fmt.Errorf("查询 Release 失败：%w", err)
	}
	var one releaseInfo
	if err := json.Unmarshal(body, &one); err == nil && one.TagName != "" {
		return &one, nil
	}
	var many []releaseInfo
	if err := json.Unmarshal(body, &many); err == nil && len(many) > 0 {
		return &many[0], nil
	}
	return nil, fmt.Errorf("无法解析 Release 响应（%d 字节），检查 UPDATE_API 是否指向 release 接口", len(body))
}

// verify 用 Release 里的 checksums.txt 校验包内容（格式：<sha256>  <文件名>）。
func verify(data []byte, name, sumsURL string) error {
	text, err := get(sumsURL)
	if err != nil {
		return fmt.Errorf("下载 checksums.txt 失败：%w", err)
	}
	sum := sha256.Sum256(data)
	got := hex.EncodeToString(sum[:])
	for _, line := range strings.Split(string(text), "\n") {
		fields := strings.Fields(line)
		if len(fields) < 2 {
			continue
		}
		// 形如 "<hash>  ./go-shell-linux-amd64.tar.gz"：sha256sum 的路径带 ./ 前缀，
		// 二进制模式还会带 *，统一剥掉再比文件名
		file := strings.TrimPrefix(fields[len(fields)-1], "*")
		file = strings.TrimPrefix(file, "./")
		if file != name {
			continue
		}
		if !strings.EqualFold(fields[0], got) {
			return fmt.Errorf("%s 的 sha256 不匹配（期望 %s，实际 %s）", name, fields[0], got)
		}
		return nil
	}
	return fmt.Errorf("checksums.txt 里没有 %s 的记录", name)
}

// extract 从 tar.gz / zip 里取出可执行文件。
func extract(data []byte, name string) ([]byte, error) {
	if strings.HasSuffix(name, ".zip") {
		return extractZip(data)
	}
	return extractTarGz(data)
}

func extractTarGz(data []byte) ([]byte, error) {
	zr, err := gzip.NewReader(bytes.NewReader(data))
	if err != nil {
		return nil, err
	}
	defer zr.Close()
	tr := tar.NewReader(zr)
	for {
		hdr, err := tr.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			return nil, err
		}
		if hdr.Typeflag != tar.TypeReg || filepath.Base(hdr.Name) != "go-shell" {
			continue
		}
		return io.ReadAll(tr)
	}
	return nil, fmt.Errorf("包里没有可执行文件 go-shell")
}

func extractZip(data []byte) ([]byte, error) {
	zr, err := zip.NewReader(bytes.NewReader(data), int64(len(data)))
	if err != nil {
		return nil, err
	}
	for _, f := range zr.File {
		if filepath.Base(f.Name) != "go-shell.exe" {
			continue
		}
		rc, err := f.Open()
		if err != nil {
			return nil, err
		}
		data, err := io.ReadAll(rc)
		rc.Close()
		if err != nil {
			return nil, err
		}
		return data, nil
	}
	return nil, fmt.Errorf("包里没有可执行文件 go-shell.exe")
}

// executablePath 返回真实可执行文件路径（跟随符号链接，避免替换到软链本身）。
func executablePath() string {
	exe, err := os.Executable()
	if err != nil {
		return os.Args[0]
	}
	if real, err := filepath.EvalSymlinks(exe); err == nil {
		return real
	}
	return exe
}

// replace 在原地替换二进制。
//
// Windows 不允许覆盖正在运行的文件，但允许改名，所以先把旧文件挪成 .old，
// 再把新文件改名到位；旧文件删不掉就留着，下次更新时再清。
func replace(exe string, bin []byte) error {
	dir := filepath.Dir(exe)
	tmp, err := os.CreateTemp(dir, ".go-shell-new-*")
	if err != nil {
		return fmt.Errorf("无法在 %s 写临时文件（需要目录写权限，可能要用 sudo）：%w", dir, err)
	}
	tmpName := tmp.Name()
	defer os.Remove(tmpName) // 改名成功后这里会失败，忽略

	if _, err := tmp.Write(bin); err != nil {
		tmp.Close()
		return fmt.Errorf("写入新二进制失败：%w", err)
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	if err := os.Chmod(tmpName, 0o755); err != nil && runtime.GOOS != "windows" {
		return fmt.Errorf("设置执行权限失败：%w", err)
	}

	if runtime.GOOS == "windows" {
		old := exe + ".old"
		os.Remove(old) // 上次残留
		if err := os.Rename(exe, old); err != nil {
			return fmt.Errorf("无法移动正在运行的 %s（%w）", exe, err)
		}
		if err := os.Rename(tmpName, exe); err != nil {
			os.Rename(old, exe) // 尽力回滚
			return fmt.Errorf("替换失败：%w", err)
		}
		os.Remove(old)
		return nil
	}

	// Linux/macOS：rename 覆盖运行中的文件是原子的，进程继续用旧 inode
	if err := os.Rename(tmpName, exe); err != nil {
		return fmt.Errorf("替换 %s 失败（需要写权限，可能要用 sudo）：%w", exe, err)
	}
	return nil
}

// get 发起 GET 并读取全部响应体（带 UA 与超时）。
func get(rawURL string) ([]byte, error) {
	req, err := http.NewRequest(http.MethodGet, rawURL, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("User-Agent", userAgent)
	client, err := httpClient()
	if err != nil {
		return nil, err
	}
	resp, err := client.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("HTTP %d", resp.StatusCode)
	}
	return io.ReadAll(resp.Body)
}

// httpClient：私网地址绕开代理。
// 本机常驻 HTTP_PROXY 时，Gitea（192.168.x）的请求会被塞进代理而拿不到，
// 所以这里对私网 / 环回目标强制直连。
func httpClient() (*http.Client, error) {
	tr := &http.Transport{
		Proxy:               proxyFor,
		DialContext:         (&net.Dialer{Timeout: 15 * time.Second}).DialContext,
		TLSHandshakeTimeout: 15 * time.Second,
	}
	if err := tlsconfig.Apply(tr); err != nil {
		return nil, err
	}
	return &http.Client{Transport: tr, Timeout: 5 * time.Minute}, nil
}

func proxyFor(req *http.Request) (*url.URL, error) {
	if isPrivateHost(req.URL.Hostname()) {
		return nil, nil
	}
	return http.ProxyFromEnvironment(req)
}

// isPrivateHost：环回 / 私网 / 局域网名（无点的主机名）视为内网，直连。
func isPrivateHost(host string) bool {
	if host == "" || host == "localhost" {
		return true
	}
	if !strings.Contains(host, ".") {
		return true // nuc5 / aml 这类内网短名
	}
	ip := net.ParseIP(host)
	if ip == nil {
		return false
	}
	return ip.IsLoopback() || ip.IsPrivate()
}
