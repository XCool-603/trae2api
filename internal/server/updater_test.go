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
	"fmt"
	"net/http"
	"net/http/httptest"
	"runtime"
	"strings"
	"testing"

	"trae2api/internal/config"
)

// TestIsNewerVersion 测试语义化版本号比较。
func TestIsNewerVersion(t *testing.T) {
	cases := []struct {
		latest  string
		current string
		want    bool
	}{
		{"0.2.0", "0.1.0", true},
		{"v0.2.0", "0.1.0", true},
		{"0.1.1", "0.1.0", true},
		{"1.0.0", "0.9.9", true},
		{"0.1.0", "0.1.0", false},
		{"v0.1.0", "0.1.0", false},
		{"0.1.0", "0.2.0", false},
		{"0.0.9", "0.1.0", false},
		{"0.2.0-beta", "0.1.0", true},
		{"0.1.0-rc1", "0.1.0", false},
		{"", "0.1.0", false},
	}

	for _, c := range cases {
		got := isNewerVersion(c.latest, c.current)
		if got != c.want {
			t.Errorf("isNewerVersion(%q, %q) = %v, want %v", c.latest, c.current, got, c.want)
		}
	}
}

// TestExtractExecutableFromZip 测试从 zip 压缩包中解压出 trae2api 可执行文件。
func TestExtractExecutableFromZip(t *testing.T) {
	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)

	// 放入 README.md
	f1, err := zw.Create("README.md")
	if err != nil {
		t.Fatal(err)
	}
	f1.Write([]byte("docs"))

	// 放入可执行文件
	exeName := "trae2api"
	if runtime.GOOS == "windows" {
		exeName = "trae2api-windows-amd64.exe"
	}
	f2, err := zw.Create(exeName)
	if err != nil {
		t.Fatal(err)
	}
	expectedContent := []byte("fake binary executable content")
	f2.Write(expectedContent)

	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}

	extracted, err := ExtractExecutable(buf.Bytes())
	if err != nil {
		t.Fatalf("ExtractExecutable 失败: %v", err)
	}
	if !bytes.Equal(extracted, expectedContent) {
		t.Errorf("提取内容不匹配: got %q, want %q", string(extracted), string(expectedContent))
	}
}

// TestExtractExecutableFromTarGz 测试从 tar.gz 压缩包中解压出 trae2api 可执行文件。
func TestExtractExecutableFromTarGz(t *testing.T) {
	var buf bytes.Buffer
	gw := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gw)

	expectedContent := []byte("linux binary content")
	hdr := &tar.Header{
		Name: "trae2api-linux-amd64",
		Mode: 0755,
		Size: int64(len(expectedContent)),
	}
	if err := tw.WriteHeader(hdr); err != nil {
		t.Fatal(err)
	}
	if _, err := tw.Write(expectedContent); err != nil {
		t.Fatal(err)
	}

	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	if err := gw.Close(); err != nil {
		t.Fatal(err)
	}

	extracted, err := ExtractExecutable(buf.Bytes())
	if err != nil {
		t.Fatalf("ExtractExecutable 失败: %v", err)
	}
	if !bytes.Equal(extracted, expectedContent) {
		t.Errorf("提取内容不匹配: got %q, want %q", string(extracted), string(expectedContent))
	}
}

// TestCheckUpdateMockServer 使用 mock server 测试完整的更新检测逻辑。
func TestCheckUpdateMockServer(t *testing.T) {
	mockRel := ghRelease{
		TagName:     "v0.9.0",
		Name:        "Trae2Api v0.9.0",
		Body:        "## 更新说明\n- 支持自动更新\n- 性能优化",
		HTMLURL:     "https://github.com/XCool-603/trae2api/releases/tag/v0.9.0",
		PublishedAt: "2026-10-15T12:00:00Z",
		Assets: []ghReleaseAsset{
			{
				Name:               "trae2api-windows-amd64.zip",
				BrowserDownloadURL: "https://example.com/trae2api-windows-amd64.zip",
				Size:               10240,
			},
			{
				Name:               "trae2api-linux-amd64.tar.gz",
				BrowserDownloadURL: "https://example.com/trae2api-linux-amd64.tar.gz",
				Size:               10240,
			},
			{
				Name:               "trae2api-darwin-arm64.tar.gz",
				BrowserDownloadURL: "https://example.com/trae2api-darwin-arm64.tar.gz",
				Size:               10240,
			},
		},
	}

	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(mockRel)
	}))
	defer ts.Close()

	t.Setenv("TRAE2API_UPDATE_URL", ts.URL)

	res, err := CheckUpdate(context.Background(), "test/repo", "0.1.0")
	if err != nil {
		t.Fatalf("CheckUpdate 出错: %v", err)
	}

	if !res.Supported {
		t.Error("res.Supported 应为 true")
	}
	if !res.HasUpdate {
		t.Error("res.HasUpdate 应为 true（最新版 0.9.0 > 当前 0.1.0）")
	}
	if res.Latest != "0.9.0" {
		t.Errorf("res.Latest = %q, want 0.9.0", res.Latest)
	}
	if res.DownloadURL == "" {
		t.Error("res.DownloadURL 不应为空")
	}
	if res.ReleaseNotes != mockRel.Body {
		t.Errorf("res.ReleaseNotes = %q, want %q", res.ReleaseNotes, mockRel.Body)
	}
}

// TestUpdateApplyRequireAdmin 测试更新应用接口权限。
func TestUpdateApplyRequireAdmin(t *testing.T) {
	s := newDSHTestServer(t)
	s.cfg = &config.Config{APIKey: "secret-key"}
	h := s.Handler()

	// 未提供 Key -> 401
	w := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "/admin/system/update/apply", nil)
	h.ServeHTTP(w, req)
	if w.Code != http.StatusUnauthorized {
		t.Errorf("POST /admin/system/update/apply 未鉴权应为 401，实际为 %d", w.Code)
	}

	// GET 检查更新公开只读 -> 200
	w2 := httptest.NewRecorder()
	req2 := httptest.NewRequest(http.MethodGet, "/admin/system/update/check", nil)
	h.ServeHTTP(w2, req2)
	if w2.Code != http.StatusOK {
		t.Errorf("GET /admin/system/update/check 应为 200，实际为 %d", w2.Code)
	}
}

// TestCheckUpdateInDocker 测试在 Docker 容器环境下检查更新的行为。
// 即使在 Docker 中，也应正常获取最新版本、更新日志并标记 IsDocker。
func TestCheckUpdateInDocker(t *testing.T) {
	mockRel := ghRelease{
		TagName:     "v0.9.0",
		Name:        "Trae2Api v0.9.0",
		Body:        "## 更新说明\n- Docker 支持 Watchtower 自动更新",
		HTMLURL:     "https://github.com/XCool-603/trae2api/releases/tag/v0.9.0",
		PublishedAt: "2026-10-15T12:00:00Z",
	}

	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(mockRel)
	}))
	defer ts.Close()

	t.Setenv("TRAE2API_UPDATE_URL", ts.URL)
	t.Setenv("TEST_IS_DOCKER", "1")

	res, err := CheckUpdate(context.Background(), "test/repo", "0.1.0")
	if err != nil {
		t.Fatalf("CheckUpdate 出错: %v", err)
	}

	if !res.IsDocker {
		t.Error("res.IsDocker 应为 true")
	}
	if res.Supported {
		t.Error("Docker 环境下 res.Supported 应为 false（引导走镜像更新而非二进制热替）")
	}
	if !res.HasUpdate {
		t.Error("Docker 环境下 res.HasUpdate 应为 true（最新版 0.9.0 > 当前 0.1.0）")
	}
	if res.Latest != "0.9.0" {
		t.Errorf("res.Latest = %q, want 0.9.0", res.Latest)
	}
	if res.ReleaseNotes != mockRel.Body {
		t.Errorf("res.ReleaseNotes = %q, want %q", res.ReleaseNotes, mockRel.Body)
	}
	if res.Reason == "" {
		t.Error("Docker 环境下 res.Reason 应提供更新指引说明")
	}
}

// TestCheckUpdateInDockerHotUpdate 验证支持容器热更新的镜像环境（TRAE2API_ENTRYPOINT=1）：
// Supported 与 DockerHotUpdate 均为 true，且能正常返回匹配资产与 SHA256SUMS 链接。
func TestCheckUpdateInDockerHotUpdate(t *testing.T) {
	mockRel := ghRelease{
		TagName: "v0.9.0",
		Assets: []ghReleaseAsset{
			{Name: "trae2api-windows-amd64.zip", BrowserDownloadURL: "https://example.com/win.zip", Size: 100},
			{Name: "trae2api-linux-amd64.tar.gz", BrowserDownloadURL: "https://example.com/lin64.tar.gz", Size: 2048},
			{Name: "trae2api-darwin-arm64.tar.gz", BrowserDownloadURL: "https://example.com/macarm.tar.gz", Size: 2048},
			{Name: "SHA256SUMS", BrowserDownloadURL: "https://example.com/SHA256SUMS", Size: 256},
		},
	}
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(mockRel)
	}))
	defer ts.Close()

	t.Setenv("TRAE2API_UPDATE_URL", ts.URL)
	t.Setenv("TEST_IS_DOCKER", "1")
	t.Setenv("TEST_DOCKER_HOT_UPDATE", "1")

	res, err := CheckUpdate(context.Background(), "test/repo", "0.2.7")
	if err != nil {
		t.Fatalf("CheckUpdate err: %v", err)
	}
	if !res.IsDocker || !res.DockerHotUpdate || !res.Supported {
		t.Fatalf("Docker 热更环境标记异常: is_docker=%v hot=%v supported=%v", res.IsDocker, res.DockerHotUpdate, res.Supported)
	}
	if res.ChecksumURL == "" {
		t.Error("应解析出 ChecksumURL")
	}
	if res.AssetSize <= 0 {
		t.Error("应解析出 AssetSize")
	}
}

// TestDownloadAndVerifyAsset 验证 SHA256 校验通过与篡改拦截。
func TestDownloadAndVerifyAsset(t *testing.T) {
	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)
	f, err := zw.Create("trae2api.exe")
	if err != nil {
		t.Fatal(err)
	}
	_, _ = f.Write([]byte("good-binary"))
	_ = zw.Close()

	rawZip := buf.Bytes()
	sum := sha256.Sum256(rawZip)
	validSums := fmt.Sprintf("%s  trae2api-windows-amd64.zip\n", hex.EncodeToString(sum[:]))
	badSums := strings.Repeat("0", 64) + "  trae2api-windows-amd64.zip\n"

	useBadSum := false
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/pkg.zip":
			_, _ = w.Write(rawZip)
		case "/SHA256SUMS":
			if useBadSum {
				_, _ = w.Write([]byte(badSums))
			} else {
				_, _ = w.Write([]byte(validSums))
			}
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	bin, verified, err := DownloadAndVerifyAsset(context.Background(), srv.URL+"/pkg.zip", srv.URL+"/SHA256SUMS", "trae2api-windows-amd64.zip")
	if err != nil {
		t.Fatalf("校验通过场景失败: %v", err)
	}
	if !verified || string(bin) != "good-binary" {
		t.Fatalf("结果不符: verified=%v content=%q", verified, string(bin))
	}

	useBadSum = true
	if _, _, err := DownloadAndVerifyAsset(context.Background(), srv.URL+"/pkg.zip", srv.URL+"/SHA256SUMS", "trae2api-windows-amd64.zip"); err == nil {
		t.Fatal("SHA256 不匹配时必须报错拒绝替换")
	}
}

// TestUpdateConfigEndpoint 验证后台自动更新开关的持久化与接口鉴权。
func TestUpdateConfigEndpoint(t *testing.T) {
	s := newDSHTestServer(t)
	dir := t.TempDir()
	s.cfg = &config.Config{DataDir: dir}
	s.cfg.Update.Enabled = true
	s.updatePrefs = newUpdatePrefsStore(dir)
	h := s.Handler()

	// 打开后台自动更新
	req := httptest.NewRequest(http.MethodPost, "/admin/system/update/config", strings.NewReader(`{"auto_apply":true}`))
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	h.ServeHTTP(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("POST /admin/system/update/config status=%d body=%s", w.Code, w.Body.String())
	}

	// 新建一个 updatePrefsStore 读取同一目录，确认已持久化
	reloaded := newUpdatePrefsStore(dir)
	if !reloaded.AutoApply(false) {
		t.Error("auto_apply=true 应已持久化到 update.json")
	}
}
