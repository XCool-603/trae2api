package server

import (
	"archive/tar"
	"archive/zip"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

// UpdateCheckResponse 是 GET /admin/system/update/check 的标准响应结构。
type UpdateCheckResponse struct {
	Supported       bool   `json:"supported"`
	IsDocker        bool   `json:"is_docker"`
	DockerHotUpdate bool   `json:"docker_hot_update,omitempty"`
	AutoApply       bool   `json:"auto_apply"`
	Updating        bool   `json:"updating,omitempty"`
	Current         string `json:"current"`
	Latest          string `json:"latest,omitempty"`
	HasUpdate       bool   `json:"has_update"`
	ReleaseNotes    string `json:"release_notes,omitempty"`
	DownloadURL     string `json:"download_url,omitempty"`
	AssetName       string `json:"asset_name,omitempty"`
	AssetSize       int64  `json:"asset_size,omitempty"`
	ChecksumURL     string `json:"checksum_url,omitempty"`
	HTMLURL         string `json:"html_url,omitempty"`
	PublishedAt     string `json:"published_at,omitempty"`
	LastCheckAt     string `json:"last_check_at,omitempty"`
	Reason          string `json:"reason,omitempty"`
}

// ErrUpdateInProgress 表示当前已有更新任务在执行中（用于返回 409）。
var ErrUpdateInProgress = errors.New("已有升级任务正在进行中，请稍候")

var (
	updateApplyMu sync.Mutex
	updateBusyMu  sync.Mutex
	updateBusy    bool
)

func isUpdateBusy() bool {
	updateBusyMu.Lock()
	defer updateBusyMu.Unlock()
	return updateBusy
}

func setUpdateBusy(v bool) {
	updateBusyMu.Lock()
	updateBusy = v
	updateBusyMu.Unlock()
}

type ghReleaseAsset struct {
	Name               string `json:"name"`
	BrowserDownloadURL string `json:"browser_download_url"`
	Size               int64  `json:"size"`
}

type ghRelease struct {
	TagName     string           `json:"tag_name"`
	Name        string           `json:"name"`
	Body        string           `json:"body"`
	HTMLURL     string           `json:"html_url"`
	PublishedAt string           `json:"published_at"`
	Assets      []ghReleaseAsset `json:"assets"`
}

// CheckUpdate 从 GitHub Releases 检查最新可用版本。
func CheckUpdate(ctx context.Context, repo, currentVer string) (*UpdateCheckResponse, error) {
	isDocker := isDockerContainer()
	hotDocker := isDocker && canDockerHotUpdate()
	canSelfUpdate := !isDocker || hotDocker

	repo = strings.TrimSpace(repo)
	if repo == "" {
		repo = "XCool-603/trae2api"
	}

	apiURL := os.Getenv("TRAE2API_UPDATE_URL")
	if apiURL == "" {
		apiURL = fmt.Sprintf("https://api.github.com/repos/%s/releases/latest", repo)
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, apiURL, nil)
	if err != nil {
		return nil, fmt.Errorf("构造更新检查请求失败: %w", err)
	}
	req.Header.Set("Accept", "application/vnd.github.v3+json")
	req.Header.Set("User-Agent", "trae2api-updater/"+Version)

	client := &http.Client{Timeout: 15 * time.Second}
	resp, err := client.Do(req)
	if err != nil {
		return &UpdateCheckResponse{
			Supported:       canSelfUpdate,
			IsDocker:        isDocker,
			DockerHotUpdate: hotDocker,
			Updating:        isUpdateBusy(),
			Current:         currentVer,
			HasUpdate:       false,
			LastCheckAt:     time.Now().Format(time.RFC3339),
			Reason:          fmt.Sprintf("连接发布服务器失败: %v", err),
		}, nil
	}
	defer resp.Body.Close()

	if resp.StatusCode == http.StatusNotFound {
		return &UpdateCheckResponse{
			Supported:       canSelfUpdate,
			IsDocker:        isDocker,
			DockerHotUpdate: hotDocker,
			Updating:        isUpdateBusy(),
			Current:         currentVer,
			Latest:          currentVer,
			HasUpdate:       false,
			LastCheckAt:     time.Now().Format(time.RFC3339),
			Reason:          fmt.Sprintf("仓库 %s 暂无已发布的 Release 版本", repo),
		}, nil
	}

	if resp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		return &UpdateCheckResponse{
			Supported:       canSelfUpdate,
			IsDocker:        isDocker,
			DockerHotUpdate: hotDocker,
			Updating:        isUpdateBusy(),
			Current:         currentVer,
			HasUpdate:       false,
			LastCheckAt:     time.Now().Format(time.RFC3339),
			Reason:          fmt.Sprintf("检查更新失败 (HTTP %d): %s", resp.StatusCode, strings.TrimSpace(string(body))),
		}, nil
	}

	var rel ghRelease
	if err := json.NewDecoder(resp.Body).Decode(&rel); err != nil {
		return nil, fmt.Errorf("解析 Release 响应失败: %w", err)
	}

	latestVer := strings.TrimPrefix(strings.TrimSpace(rel.TagName), "v")
	hasUpdate := isNewerVersion(latestVer, currentVer)

	res := &UpdateCheckResponse{
		Supported:       canSelfUpdate,
		IsDocker:        isDocker,
		DockerHotUpdate: hotDocker,
		Updating:        isUpdateBusy(),
		Current:         currentVer,
		Latest:          latestVer,
		HasUpdate:       hasUpdate,
		ReleaseNotes:    rel.Body,
		HTMLURL:         rel.HTMLURL,
		PublishedAt:     rel.PublishedAt,
		LastCheckAt:     time.Now().Format(time.RFC3339),
	}

	if !canSelfUpdate {
		if hasUpdate {
			res.Reason = "当前运行在只读 Docker 容器中。升级到最新镜像即可支持控制台内一键热更，也可使用 Watchtower 或 `docker compose pull && docker compose up -d` 升级。"
		}
		return res, nil
	}

	matchedAsset := findMatchingAsset(rel.Assets, runtime.GOOS, runtime.GOARCH)
	if matchedAsset != nil {
		res.DownloadURL = matchedAsset.BrowserDownloadURL
		res.AssetName = matchedAsset.Name
		res.AssetSize = matchedAsset.Size
	} else if hasUpdate {
		res.Reason = fmt.Sprintf("发现新版本 %s，但未找到匹配当前平台 (%s/%s) 的构建产物", latestVer, runtime.GOOS, runtime.GOARCH)
	}
	if cs := findChecksumAsset(rel.Assets); cs != nil {
		res.ChecksumURL = cs.BrowserDownloadURL
	}

	return res, nil
}

// findMatchingAsset 根据操作系统和架构从 assets 中挑选最匹配的包。
func findMatchingAsset(assets []ghReleaseAsset, targetOS, targetArch string) *ghReleaseAsset {
	var candidates []ghReleaseAsset
	for _, a := range assets {
		name := strings.ToLower(a.Name)
		if strings.Contains(name, targetOS) && strings.Contains(name, targetArch) {
			candidates = append(candidates, a)
		}
	}

	if len(candidates) == 0 {
		return nil
	}

	// 优先选压缩包或直接可执行文件
	for _, c := range candidates {
		name := strings.ToLower(c.Name)
		if strings.HasSuffix(name, ".zip") || strings.HasSuffix(name, ".tar.gz") {
			return &c
		}
	}
	return &candidates[0]
}

// findChecksumAsset 查找 Release 中的 SHA256SUMS 校验文件。
func findChecksumAsset(assets []ghReleaseAsset) *ghReleaseAsset {
	for _, a := range assets {
		if strings.EqualFold(strings.TrimSpace(a.Name), "SHA256SUMS") {
			c := a
			return &c
		}
	}
	return nil
}

// isNewerVersion 比较两版本号，若 latest > current 则返回 true。
func isNewerVersion(latest, current string) bool {
	latest = strings.TrimPrefix(strings.TrimSpace(latest), "v")
	current = strings.TrimPrefix(strings.TrimSpace(current), "v")
	if latest == "" || latest == current {
		return false
	}

	lParts := splitVersion(latest)
	cParts := splitVersion(current)

	maxLen := len(lParts)
	if len(cParts) > maxLen {
		maxLen = len(cParts)
	}

	for i := 0; i < maxLen; i++ {
		lNum := 0
		if i < len(lParts) {
			lNum = lParts[i]
		}
		cNum := 0
		if i < len(cParts) {
			cNum = cParts[i]
		}
		if lNum > cNum {
			return true
		}
		if lNum < cNum {
			return false
		}
	}
	return false
}

func splitVersion(v string) []int {
	parts := strings.Split(v, ".")
	nums := make([]int, 0, len(parts))
	for _, p := range parts {
		// 截掉可能存在的 pre-release / build 尾巴（如 0.2.7-beta 或 0.2.7+abc）
		if idx := strings.IndexAny(p, "-+"); idx >= 0 {
			p = p[:idx]
		}
		n, _ := strconv.Atoi(p)
		nums = append(nums, n)
	}
	return nums
}

// buildMirrorURLs 为 GitHub 资源构造加速镜像与原始 URL 候选列表。
func buildMirrorURLs(rawURL string) []string {
	urls := []string{rawURL}
	if ghProxy := strings.TrimRight(os.Getenv("GH_PROXY"), "/"); ghProxy != "" {
		urls = append([]string{ghProxy + "/" + rawURL}, urls...)
	} else if strings.Contains(rawURL, "github.com") {
		mirrors := []string{
			"https://ghfast.top/",
			"https://ghproxy.net/",
			"https://mirror.ghproxy.com/",
		}
		for _, m := range mirrors {
			urls = append(urls, m+rawURL)
		}
	}
	return urls
}

func downloadWithMirrors(ctx context.Context, rawURL string, timeout time.Duration) ([]byte, error) {
	urlsToTry := buildMirrorURLs(rawURL)
	var lastErr error
	for _, u := range urlsToTry {
		data, err := downloadSingleAsset(ctx, u, timeout)
		if err == nil {
			return data, nil
		}
		lastErr = err
	}
	return nil, fmt.Errorf("下载失败 (尝试了 %d 个源): %w", len(urlsToTry), lastErr)
}

// DownloadAndExtractAsset 下载并解压出新的可执行文件字节（保留兼容签名）。
func DownloadAndExtractAsset(ctx context.Context, downloadURL string) ([]byte, error) {
	data, err := downloadWithMirrors(ctx, downloadURL, 5*time.Minute)
	if err != nil {
		return nil, fmt.Errorf("下载更新包失败: %w", err)
	}
	return ExtractExecutable(data)
}

// DownloadAndVerifyAsset 下载更新包并在提供 checksumURL 时进行 SHA256 完整性校验，随后解压出可执行文件字节。
func DownloadAndVerifyAsset(ctx context.Context, downloadURL, checksumURL, assetName string) (bin []byte, verified bool, err error) {
	raw, err := downloadWithMirrors(ctx, downloadURL, 5*time.Minute)
	if err != nil {
		return nil, false, fmt.Errorf("下载更新包失败: %w", err)
	}

	if checksumURL != "" && assetName != "" {
		sumBytes, sumErr := downloadWithMirrors(ctx, checksumURL, 20*time.Second)
		if sumErr != nil {
			return nil, false, fmt.Errorf("下载校验和文件 SHA256SUMS 失败: %w", sumErr)
		}
		wantHex, found := parseSHA256Sums(string(sumBytes), assetName)
		if !found {
			return nil, false, fmt.Errorf("SHA256SUMS 中未找到 %q 的校验值，已中止更新", assetName)
		}
		got := sha256.Sum256(raw)
		gotHex := hex.EncodeToString(got[:])
		if !strings.EqualFold(gotHex, wantHex) {
			return nil, false, fmt.Errorf("更新包 SHA256 校验失败: 期望 %s, 实际 %s", wantHex, gotHex)
		}
		verified = true
	}

	bin, err = ExtractExecutable(raw)
	if err != nil {
		return nil, verified, err
	}
	return bin, verified, nil
}

// parseSHA256Sums 从 sha256sum 输出格式中解析目标文件对应的 64 位 hex 摘要。
func parseSHA256Sums(content, targetName string) (string, bool) {
	base := filepath.Base(targetName)
	for _, line := range strings.Split(content, "\n") {
		fields := strings.Fields(strings.TrimSpace(line))
		if len(fields) < 2 {
			continue
		}
		hash := strings.TrimSpace(fields[0])
		name := strings.TrimPrefix(strings.TrimSpace(fields[1]), "*")
		if len(hash) == 64 && (name == targetName || filepath.Base(name) == base) {
			return hash, true
		}
	}
	return "", false
}

func downloadSingleAsset(ctx context.Context, u string, timeout time.Duration) ([]byte, error) {
	if timeout <= 0 {
		timeout = 2 * time.Minute
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		return nil, fmt.Errorf("构造下载请求失败: %w", err)
	}
	req.Header.Set("User-Agent", "trae2api-updater/"+Version)

	client := &http.Client{Timeout: timeout}
	resp, err := client.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("HTTP %d", resp.StatusCode)
	}

	data, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, fmt.Errorf("读取更新包数据失败: %w", err)
	}
	return data, nil
}

// ExtractExecutable 从原始数据中提取可执行文件内容（兼容 zip、tar.gz 或纯二进制）。
func ExtractExecutable(data []byte) ([]byte, error) {
	if len(data) < 4 {
		return nil, fmt.Errorf("数据长度不足")
	}

	// 1. zip 文件（魔数 PK\x03\x04）
	if bytes.HasPrefix(data, []byte("PK\x03\x04")) {
		zr, err := zip.NewReader(bytes.NewReader(data), int64(len(data)))
		if err != nil {
			return nil, fmt.Errorf("解析 zip 文件失败: %w", err)
		}
		for _, f := range zr.File {
			name := strings.ToLower(f.Name)
			if f.FileInfo().IsDir() {
				continue
			}
			if strings.Contains(name, "trae2api") && (strings.HasSuffix(name, ".exe") || !strings.Contains(name, ".")) {
				rc, err := f.Open()
				if err != nil {
					return nil, fmt.Errorf("读取 zip 中可执行文件失败: %w", err)
				}
				defer rc.Close()
				return io.ReadAll(rc)
			}
		}
		return nil, fmt.Errorf("zip 包中未找到 trae2api 可执行文件")
	}

	// 2. tar.gz 文件（gzip 魔数 \x1f\x8b）
	if bytes.HasPrefix(data, []byte("\x1f\x8b")) {
		gr, err := gzip.NewReader(bytes.NewReader(data))
		if err != nil {
			return nil, fmt.Errorf("解析 gzip 文件失败: %w", err)
		}
		defer gr.Close()

		tr := tar.NewReader(gr)
		for {
			hdr, err := tr.Next()
			if err == io.EOF {
				break
			}
			if err != nil {
				return nil, fmt.Errorf("读取 tar 归档失败: %w", err)
			}
			name := strings.ToLower(hdr.Name)
			if !hdr.FileInfo().IsDir() && strings.Contains(name, "trae2api") {
				return io.ReadAll(tr)
			}
		}
		return nil, fmt.Errorf("tar.gz 包中未找到 trae2api 可执行文件")
	}

	// 3. 直接就是二进制文件
	return data, nil
}

// isDockerContainer 探测当前进程是否运行在 Docker 容器内部。
func isDockerContainer() bool {
	if testing.Testing() {
		return os.Getenv("TEST_IS_DOCKER") == "1"
	}
	if _, err := os.Stat("/.dockerenv"); err == nil {
		return true
	}
	data, err := os.ReadFile("/proc/1/cgroup")
	if err == nil && (strings.Contains(string(data), "docker") || strings.Contains(string(data), "containerd")) {
		return true
	}
	return false
}

// canDockerHotUpdate 判断当前 Docker 容器是否支持容器内一键热更新。
//
// 当镜像由本项目的新版 Dockerfile 构建（含 docker-entrypoint.sh 并设 TRAE2API_ENTRYPOINT=1，
// 且 /app/bin 或 /app/data 对运行用户可写）时返回 true。
func canDockerHotUpdate() bool {
	if testing.Testing() {
		return os.Getenv("TEST_DOCKER_HOT_UPDATE") == "1"
	}
	if os.Getenv("TRAE2API_ENTRYPOINT") == "1" {
		return true
	}
	// 兼容检查：若当前二进制所在目录可写，也支持原地替换 + 退出重启
	exePath, err := os.Executable()
	if err == nil {
		if realPath, err := filepath.EvalSymlinks(exePath); err == nil {
			dir := filepath.Dir(realPath)
			if f, err := os.CreateTemp(dir, ".perm-probe-*"); err == nil {
				name := f.Name()
				_ = f.Close()
				_ = os.Remove(name)
				return true
			}
		}
	}
	return false
}

// atomicWriteExecutable 把新二进制原子写入目标路径（先写临时文件，chmod 0755，再 rename 覆盖）。
func atomicWriteExecutable(targetPath string, newBinary []byte) error {
	dir := filepath.Dir(targetPath)
	if err := os.MkdirAll(dir, 0755); err != nil {
		return fmt.Errorf("创建目标目录失败: %w", err)
	}
	tmpFile, err := os.CreateTemp(dir, "trae2api-new-*")
	if err != nil {
		return fmt.Errorf("创建临时更新文件失败: %w", err)
	}
	tmpPath := tmpFile.Name()

	if _, err := tmpFile.Write(newBinary); err != nil {
		tmpFile.Close()
		_ = os.Remove(tmpPath)
		return fmt.Errorf("写入新可执行文件失败: %w", err)
	}
	tmpFile.Close()

	if err := os.Chmod(tmpPath, 0755); err != nil {
		_ = os.Remove(tmpPath)
		return fmt.Errorf("修改新文件执行权限失败: %w", err)
	}

	oldPath := targetPath + ".old"
	_ = os.Remove(oldPath)
	if _, statErr := os.Stat(targetPath); statErr == nil {
		if err := os.Rename(targetPath, oldPath); err != nil {
			_ = os.Remove(tmpPath)
			return fmt.Errorf("备份当前可执行文件失败: %w", err)
		}
	}

	if err := os.Rename(tmpPath, targetPath); err != nil {
		_ = os.Rename(oldPath, targetPath)
		_ = os.Remove(tmpPath)
		return fmt.Errorf("应用新可执行文件失败（已尝试回滚）: %w", err)
	}
	_ = os.Remove(oldPath)
	return nil
}

// ReplaceCurrentExecutable 将当前运行的可执行文件热替换为新版本内容。
func ReplaceCurrentExecutable(newBinary []byte) error {
	if testing.Testing() {
		return nil
	}
	if isDockerContainer() {
		if !canDockerHotUpdate() {
			return fmt.Errorf("当前运行在只读 Docker 容器中。请升级镜像（`git pull && docker compose up -d --build` 或 `docker compose pull && docker compose up -d`）以启用容器内一键热更新")
		}
		// Docker 持久热更策略：
		//   1. 若挂载了 /app/data（持久化命名卷），先写入 /app/data/bin/trae2api，重启与重建均保留；
		//   2. 同时尝试更新 /app/bin/trae2api（或当前二进制路径）兜底。
		var wroteAny bool
		if st, err := os.Stat("/app/data"); err == nil && st.IsDir() {
			if err := atomicWriteExecutable("/app/data/bin/trae2api", newBinary); err == nil {
				wroteAny = true
			}
		}
		if exePath, err := os.Executable(); err == nil {
			if realPath, err := filepath.EvalSymlinks(exePath); err == nil {
				if err := atomicWriteExecutable(realPath, newBinary); err == nil {
					wroteAny = true
				}
			}
		}
		if !wroteAny {
			return fmt.Errorf("Docker 容器内无可写目标目录（/app/data/bin 或 /app/bin 均不可写）")
		}
		return nil
	}

	exePath, err := os.Executable()
	if err != nil {
		return fmt.Errorf("获取当前程序路径失败: %w", err)
	}
	exePath, err = filepath.EvalSymlinks(exePath)
	if err != nil {
		return fmt.Errorf("解析当前程序路径符号链接失败: %w", err)
	}
	return atomicWriteExecutable(exePath, newBinary)
}

// RestartSelf 尝试拉起更新后的新程序进程并退出当前进程。
func RestartSelf() error {
	if testing.Testing() {
		return nil
	}
	if isDockerContainer() {
		go func() {
			time.Sleep(500 * time.Millisecond)
			// docker-entrypoint.sh 监听退出码 42 并立即拉起新二进制，无需依赖重启策略
			if os.Getenv("TRAE2API_ENTRYPOINT") == "1" {
				os.Exit(42)
			}
			// 兼容无 entrypoint 的容器：退出码 0 交由 Docker restart: unless-stopped 拉起
			os.Exit(0)
		}()
		return nil
	}

	exePath, err := os.Executable()
	if err != nil {
		return err
	}
	exePath, err = filepath.EvalSymlinks(exePath)
	if err != nil {
		return err
	}

	cmd := exec.Command(exePath, os.Args[1:]...)
	cmd.Stdout = os.Stdout
	cmd.Stderr = os.Stderr
	cmd.Stdin = os.Stdin

	if err := cmd.Start(); err != nil {
		return fmt.Errorf("启动新版本进程失败: %w", err)
	}

	go func() {
		time.Sleep(500 * time.Millisecond)
		os.Exit(0)
	}()

	return nil
}

// updateApplyResult 记录一次自动/手动更新的执行结果。
type updateApplyResult struct {
	Version          string
	AssetName        string
	ChecksumVerified bool
}

// ApplyUpdate 执行带并发锁保护的检查 → 下载 → SHA256 校验 → 原子替换流程（不自动触发重启，由调用方决定何时 RestartSelf）。
func (s *Server) ApplyUpdate(ctx context.Context, repo string) (*updateApplyResult, error) {
	if !updateApplyMu.TryLock() {
		return nil, ErrUpdateInProgress
	}
	setUpdateBusy(true)
	defer func() {
		setUpdateBusy(false)
		updateApplyMu.Unlock()
	}()

	check, err := CheckUpdate(ctx, repo, Version)
	if err != nil {
		return nil, fmt.Errorf("检查更新失败: %w", err)
	}
	if check.DownloadURL == "" {
		msg := check.Reason
		if msg == "" {
			msg = fmt.Sprintf("未找到适合当前平台 (%s/%s) 的更新包下载链接", runtime.GOOS, runtime.GOARCH)
		}
		return nil, errors.New(msg)
	}

	s.logf("INFO: 开始更新至 %s，正在下载: %s", check.Latest, check.AssetName)
	bin, verified, err := DownloadAndVerifyAsset(ctx, check.DownloadURL, check.ChecksumURL, check.AssetName)
	if err != nil {
		return nil, err
	}
	if verified {
		s.logf("INFO: 更新包 %s SHA256 校验通过", check.AssetName)
	}

	if err := ReplaceCurrentExecutable(bin); err != nil {
		return nil, fmt.Errorf("替换可执行文件失败: %w", err)
	}

	return &updateApplyResult{
		Version:          check.Latest,
		AssetName:        check.AssetName,
		ChecksumVerified: verified,
	}, nil
}

// updatePrefsStore 持久化用户在 Web 控制台设置的后台自动更新偏好（<dataDir>/update.json）。
type updatePrefsStore struct {
	mu   sync.RWMutex
	path string
	data struct {
		AutoApply *bool `json:"auto_apply,omitempty"`
	}
}

func newUpdatePrefsStore(dataDir string) *updatePrefsStore {
	st := &updatePrefsStore{}
	if strings.TrimSpace(dataDir) == "" {
		return st
	}
	st.path = filepath.Join(dataDir, "update.json")
	if b, err := os.ReadFile(st.path); err == nil {
		_ = json.Unmarshal(b, &st.data)
	}
	return st
}

func (st *updatePrefsStore) AutoApply(fallback bool) bool {
	if st == nil {
		return fallback
	}
	st.mu.RLock()
	defer st.mu.RUnlock()
	if st.data.AutoApply != nil {
		return *st.data.AutoApply
	}
	return fallback
}

func (st *updatePrefsStore) SetAutoApply(v bool) error {
	if st == nil {
		return nil
	}
	st.mu.Lock()
	defer st.mu.Unlock()
	val := v
	st.data.AutoApply = &val
	if st.path == "" {
		return nil
	}
	if err := os.MkdirAll(filepath.Dir(st.path), 0755); err != nil {
		return err
	}
	b, err := json.MarshalIndent(st.data, "", "  ")
	if err != nil {
		return err
	}
	return os.WriteFile(st.path, b, 0644)
}
