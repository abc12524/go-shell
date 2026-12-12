// skillhub_meta.go — skill 安装元数据（.hub.json）与增量更新判断
//
// 每次安装/更新在 skill/<名称>/.hub.json 记录版本、来源与每个远程文件的 git blob SHA。
// 更新前只调 Contents API 列目录比对，不下载内容；版本不同则直接更新。
package tools

import (
	"crypto/sha1"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"
)

const hubMetaFile = ".hub.json"

// HubMeta 本地版本记录（与 Python 版 .hub.json 同字段）
type HubMeta struct {
	Name        string            `json:"name"`
	Version     string            `json:"version"`
	Repo        string            `json:"repo"`
	Branch      string            `json:"branch"`
	Type        string            `json:"type"`
	Source      string            `json:"source"`
	InstalledAt string            `json:"installed_at"`
	Files       map[string]string `json:"files"`
}

func hubMetaPath(name string) string {
	return filepath.Join(SkillDir(), name, hubMetaFile)
}

// ReadHubMeta 读取本地版本记录；缺失或损坏返回 nil
func ReadHubMeta(name string) *HubMeta {
	data, err := os.ReadFile(hubMetaPath(strings.TrimSpace(name)))
	if err != nil {
		return nil
	}
	var m HubMeta
	if err := json.Unmarshal(data, &m); err != nil {
		return nil
	}
	return &m
}

// blobSHA git blob 的 SHA-1（与 Contents API 返回的文件 sha 同口径）
func blobSHA(data []byte) string {
	h := sha1.New()
	fmt.Fprintf(h, "blob %d\x00", len(data))
	h.Write(data)
	return hex.EncodeToString(h.Sum(nil))
}

// isLocalConf 本地配置由用户维护，不计入版本比对
func isLocalConf(rel string) bool {
	base := filepath.Base(filepath.ToSlash(rel))
	return base == "config.json" || strings.HasSuffix(base, ".conf")
}

func writeHubMeta(destDir, name string, entry map[string]any, hashes map[string]string) {
	version, _ := entry["version"].(string)
	m := HubMeta{
		Name: name, Version: version, Repo: hubRepo(), Branch: hubBranch(),
		Type: hubType(), Source: HubSource(),
		InstalledAt: time.Now().UTC().Format("2006-01-02T15:04:05Z"),
		Files:       hashes,
	}
	data, err := json.MarshalIndent(m, "", "  ")
	if err != nil {
		return
	}
	tmp := filepath.Join(destDir, hubMetaFile+".tmp")
	if err := os.WriteFile(tmp, data, 0o644); err != nil {
		return
	}
	if err := os.Rename(tmp, filepath.Join(destDir, hubMetaFile)); err != nil {
		os.Remove(tmp)
	}
}

// listViaAPI 只列举 <path>/ 子树的文件 sha（不下载内容）
func listViaAPI(path string) (map[string]string, error) {
	files := map[string]string{}
	var walk func(relDir string) error
	walk = func(relDir string) error {
		full := path
		if relDir != "" {
			full = path + "/" + relDir
		}
		entries, err := contentsAPI(full)
		if err != nil {
			return err
		}
		for _, e := range entries {
			name, _ := e["name"].(string)
			rel := name
			if relDir != "" {
				rel = relDir + "/" + name
			}
			etype, _ := e["type"].(string)
			switch etype {
			case "dir":
				if err := walk(rel); err != nil {
					return err
				}
			case "file":
				sha, _ := e["sha"].(string)
				if sha != "" && !isLocalConf(rel) {
					files[rel] = sha
				}
			}
		}
		return nil
	}
	if err := walk(""); err != nil {
		return nil, err
	}
	return files, nil
}

// localChanged 本地文件与安装记录的 SHA 比对，返回被改动 / 丢失的相对路径
func localChanged(name string, files map[string]string) []string {
	var changed []string
	for rel, sha := range files {
		safe := safeRelPath(rel)
		if safe == "" {
			changed = append(changed, rel)
			continue
		}
		data, err := os.ReadFile(filepath.Join(SkillDir(), name, filepath.FromSlash(safe)))
		if err != nil || blobSHA(data) != sha {
			changed = append(changed, rel)
		}
	}
	sort.Strings(changed)
	return changed
}

// IsInstalled 本地是否存在同名 skill 目录
func IsInstalled(name string) bool {
	return localInstalled(strings.TrimSpace(name))
}

// CheckUpdate 判断已安装的 skill 是否需要更新（只列目录，不下载内容）。
// 返回 needs_update / reason / remote_version / local_version / local_modified。
func CheckUpdate(name string, index []map[string]any) (map[string]any, error) {
	name = strings.TrimSpace(name)
	if !safeSkillName(name) {
		return nil, fmt.Errorf("非法 skill名 '%s'", name)
	}
	if !localInstalled(name) {
		return nil, fmt.Errorf("未安装 skill '%s'（可用 go-shell -I %s 安装）", name, name)
	}
	if index == nil {
		var err error
		index, err = FetchIndex()
		if err != nil {
			return nil, err
		}
	}
	var entry map[string]any
	for _, s := range index {
		if n, _ := s["name"].(string); strings.TrimSpace(n) == name {
			entry = s
			break
		}
	}
	if entry == nil {
		return nil, fmt.Errorf("远程仓库没有 skill '%s'", name)
	}

	meta := ReadHubMeta(name)
	localVersion := ""
	var localFiles map[string]string
	if meta != nil {
		localVersion = meta.Version
		localFiles = meta.Files
	}
	remoteVersion, _ := entry["version"].(string)
	plan := map[string]any{
		"name":           name,
		"needs_update":   true,
		"reason":         "",
		"remote_version": remoteVersion,
		"local_version":  localVersion,
		"local_modified": localChanged(name, localFiles),
	}

	if meta == nil {
		plan["reason"] = "无本地版本记录"
		return plan, nil
	}
	if meta.Repo != hubRepo() || meta.Branch != hubBranch() {
		plan["reason"] = "来源仓库/分支已变更"
		return plan, nil
	}
	if remoteVersion != "" && localVersion != "" && remoteVersion != localVersion {
		plan["reason"] = fmt.Sprintf("版本 %s → %s", localVersion, remoteVersion)
		return plan, nil
	}
	if modified, _ := plan["local_modified"].([]string); len(modified) > 0 {
		plan["reason"] = fmt.Sprintf("本地有改动（%d 个文件），将覆盖", len(modified))
		return plan, nil
	}

	path, _ := entry["path"].(string)
	if path == "" {
		path = name
	}
	path = safeRelPath(path)
	if path == "" {
		plan["reason"] = "远程 path 非法"
		return plan, nil
	}
	remoteFiles, err := listViaAPI(path)
	if err != nil {
		plan["reason"] = fmt.Sprintf("无法比对远程文件（%v）", err)
		return plan, nil
	}

	same := len(remoteFiles) > 0 && len(remoteFiles) == len(localFiles)
	if same {
		for rel, sha := range remoteFiles {
			if localFiles[rel] != sha {
				same = false
				break
			}
		}
	}
	if same {
		plan["needs_update"] = false
		plan["reason"] = "已是最新（文件未变）"
		return plan, nil
	}

	changed, added, removed := 0, 0, 0
	for rel, sha := range remoteFiles {
		if old, ok := localFiles[rel]; ok {
			if old != sha {
				changed++
			}
		} else {
			added++
		}
	}
	for rel := range localFiles {
		if _, ok := remoteFiles[rel]; !ok {
			removed++
		}
	}
	var detail []string
	if changed > 0 {
		detail = append(detail, fmt.Sprintf("修改 %d", changed))
	}
	if added > 0 {
		detail = append(detail, fmt.Sprintf("新增 %d", added))
	}
	if removed > 0 {
		detail = append(detail, fmt.Sprintf("删除 %d", removed))
	}
	reason := "远程文件有变化"
	if len(detail) > 0 {
		reason += "（" + strings.Join(detail, "，") + "）"
	}
	plan["reason"] = reason
	return plan, nil
}

// Update 用远程最新内容覆盖已安装的 skill
func Update(name string, index []map[string]any) (map[string]any, error) {
	name = strings.TrimSpace(name)
	if !safeSkillName(name) {
		return nil, fmt.Errorf("非法 skill名 '%s'", name)
	}
	if !localInstalled(name) {
		return nil, fmt.Errorf("未安装 skill '%s'（可用 go-shell -I %s 安装）", name, name)
	}
	return installWithIndex(name, index)
}
