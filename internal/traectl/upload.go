package traectl

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"hash/crc32"
	"io"
	"net/http"
	"strings"
	"sync"
	"time"
)

const (
	// Trae IDE 多模态资源上传端点（自 Trae CN harness.dll 提取并经实测返回 HTTP 200）。
	uploadURLEndpoint    = "/api/ide/v1/get_resource_upload_url"
	uploadCommitEndpoint = "/api/ide/v1/commit_resource_upload_result"
	resourceURLEndpoint  = "/api/ide/v1/get_resource_url"

	// maxUploadImageBytes 单张图片最大体积（20 MiB）。
	maxUploadImageBytes = 20 << 20
	// uploadCacheTTL 同账号同内容图片去重缓存时长（避免多轮/重试重复上传）。
	uploadCacheTTL = 10 * time.Minute
	// uploadCacheMaxEntries 内存缓存条目上限。
	uploadCacheMaxEntries = 128
)

// UploadedImage 描述一张已上传至 Trae 对象存储（TOS / ImageX）的图片。
type UploadedImage struct {
	// URI 对象存储规范 URI（如 tos-cn-i-3hx2o39pc4/cn/.../img.png）。
	URI string
	// URL 由 /api/ide/v1/get_resource_url 返回的可访问 URL（上游返回空串时为空）。
	URL string
	// ResourceID 服务端返回的覆盖资源 ID（override_resource_id），为空时回退 URI。
	ResourceID string
	// MimeType 规范化后的图片 MIME（如 image/png）。
	MimeType string
}

// ResourceIDOrURI 返回优先用于 image_id 的标识。
func (u UploadedImage) ResourceIDOrURI() string {
	if s := strings.TrimSpace(u.ResourceID); s != "" {
		return s
	}
	return u.URI
}

// BestURL 返回优先用于 image_url.url 的地址（签出 URL 优先，否则回退 store_uri）。
func (u UploadedImage) BestURL() string {
	if s := strings.TrimSpace(u.URL); s != "" {
		return s
	}
	return u.URI
}

type uploadCacheEntry struct {
	img       UploadedImage
	expiresAt time.Time
}

var (
	uploadCacheMu sync.Mutex
	uploadCache   = map[string]uploadCacheEntry{}
)

func getCachedUpload(key string) (UploadedImage, bool) {
	uploadCacheMu.Lock()
	defer uploadCacheMu.Unlock()
	ent, ok := uploadCache[key]
	if !ok {
		return UploadedImage{}, false
	}
	if time.Now().After(ent.expiresAt) {
		delete(uploadCache, key)
		return UploadedImage{}, false
	}
	return ent.img, true
}

func putCachedUpload(key string, img UploadedImage) {
	uploadCacheMu.Lock()
	defer uploadCacheMu.Unlock()
	if len(uploadCache) >= uploadCacheMaxEntries {
		now := time.Now()
		for k, v := range uploadCache {
			if now.After(v.expiresAt) {
				delete(uploadCache, k)
			}
		}
		if len(uploadCache) >= uploadCacheMaxEntries {
			// 仍满则淘汰一个最早过期的条目
			var oldestKey string
			var oldestTime time.Time
			for k, v := range uploadCache {
				if oldestKey == "" || v.expiresAt.Before(oldestTime) {
					oldestKey, oldestTime = k, v.expiresAt
				}
			}
			delete(uploadCache, oldestKey)
		}
	}
	uploadCache[key] = uploadCacheEntry{
		img:       img,
		expiresAt: time.Now().Add(uploadCacheTTL),
	}
}

func mimeExt(mimeType string) string {
	switch mimeType {
	case "image/jpeg", "image/jpg":
		return ".jpg"
	case "image/gif":
		return ".gif"
	case "image/webp":
		return ".webp"
	case "image/bmp":
		return ".bmp"
	default:
		return ".png"
	}
}

// parseImageInput 解析 data: URL 或 http(s):// 图片 URL 为原始字节与 MIME。
func parseImageInput(ctx context.Context, cl *http.Client, rawURL string) (data []byte, mimeType string, ext string, err error) {
	u := strings.TrimSpace(rawURL)
	if u == "" {
		return nil, "", "", fmt.Errorf("traectl: 图片 URL 为空")
	}

	if strings.HasPrefix(u, "data:") {
		comma := strings.IndexByte(u, ',')
		if comma < 0 {
			return nil, "", "", fmt.Errorf("traectl: 非法 data URL（缺少逗号分隔符）")
		}
		meta := u[len("data:"):comma]
		isBase64 := false
		for _, tok := range strings.Split(meta, ";") {
			tok = strings.ToLower(strings.TrimSpace(tok))
			if tok == "base64" {
				isBase64 = true
			} else if mimeType == "" && tok != "" {
				mimeType = tok
			}
		}
		if !isBase64 {
			return nil, "", "", fmt.Errorf("traectl: 仅支持 base64 编码的 data URL 图片")
		}
		if !isSupportedImageMime(mimeType) {
			return nil, "", "", fmt.Errorf("traectl: 不支持的图片 MIME 类型 %q", mimeType)
		}
		b64 := strings.ReplaceAll(strings.TrimSpace(u[comma+1:]), "\n", "")
		b64 = strings.ReplaceAll(b64, "\r", "")
		raw, err := base64.StdEncoding.DecodeString(b64)
		if err != nil {
			return nil, "", "", fmt.Errorf("traectl: 解码图片 base64 失败: %w", err)
		}
		if len(raw) == 0 {
			return nil, "", "", fmt.Errorf("traectl: 图片数据为空")
		}
		if len(raw) > maxUploadImageBytes {
			return nil, "", "", fmt.Errorf("traectl: 图片超过 %d MiB 限制", maxUploadImageBytes>>20)
		}
		return raw, mimeType, mimeExt(mimeType), nil
	}

	if !strings.HasPrefix(u, "http://") && !strings.HasPrefix(u, "https://") {
		return nil, "", "", fmt.Errorf("traectl: 不支持的图片 URL 协议")
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		return nil, "", "", fmt.Errorf("traectl: 构造图片下载请求失败: %w", err)
	}
	resp, err := cl.Do(req)
	if err != nil {
		return nil, "", "", fmt.Errorf("traectl: 下载图片失败: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, "", "", fmt.Errorf("traectl: 下载图片返回 HTTP %d", resp.StatusCode)
	}
	raw, err := io.ReadAll(io.LimitReader(resp.Body, maxUploadImageBytes+1))
	if err != nil {
		return nil, "", "", fmt.Errorf("traectl: 读取图片响应失败: %w", err)
	}
	if len(raw) == 0 {
		return nil, "", "", fmt.Errorf("traectl: 下载到的图片为空")
	}
	if len(raw) > maxUploadImageBytes {
		return nil, "", "", fmt.Errorf("traectl: 图片超过 %d MiB 限制", maxUploadImageBytes>>20)
	}
	ct := strings.ToLower(strings.TrimSpace(resp.Header.Get("Content-Type")))
	if i := strings.IndexByte(ct, ';'); i >= 0 {
		ct = strings.TrimSpace(ct[:i])
	}
	if !isSupportedImageMime(ct) {
		ct = strings.ToLower(strings.TrimSpace(http.DetectContentType(raw)))
		if i := strings.IndexByte(ct, ';'); i >= 0 {
			ct = strings.TrimSpace(ct[:i])
		}
	}
	if !isSupportedImageMime(ct) {
		return nil, "", "", fmt.Errorf("traectl: 不支持的图片 MIME 类型 %q", ct)
	}
	return raw, ct, mimeExt(ct), nil
}

// uploadJSON 向 chat Base 的多模态上传接口发 JSON POST。
func (c *Client) uploadJSON(ctx context.Context, path string, cred Credentials, machineID, deviceID string, body any) ([]byte, int, error) {
	payload, err := json.Marshal(body)
	if err != nil {
		return nil, 0, fmt.Errorf("traectl: 序列化 %s 请求: %w", path, err)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.base()+path, bytes.NewReader(payload))
	if err != nil {
		return nil, 0, fmt.Errorf("traectl: 构造 %s 请求: %w", path, err)
	}
	hdrs := c.headers(cred, machineID, deviceID)
	hdrs["Accept"] = "application/json"
	for k, v := range hdrs {
		req.Header.Set(k, v)
	}
	resp, err := c.client().Do(req)
	if err != nil {
		return nil, 0, &TransportError{Op: path, Err: err}
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, 256<<10))
	return raw, resp.StatusCode, nil
}

type uploadURLResponse struct {
	UploadHosts []string `json:"upload_hosts"`
	StoreInfos  []struct {
		Auth               string `json:"auth"`
		StoreURI           string `json:"store_uri"`
		OverrideResourceID string `json:"override_resource_id"`
		UploadHTTPScheme   string `json:"upload_http_scheme"`
	} `json:"store_infos"`
	SessionKey string `json:"session_key"`
}

// UploadImage 将单张图片（data URL 或 http(s) URL）上传到 Trae 对象存储并提交。
//
// 流程：
//  1. POST /api/ide/v1/get_resource_upload_url  → 获取 upload_hosts / store_infos / session_key
//  2. PUT  <scheme>://<upload_host>/<store_uri> → 带 Authorization + Content-CRC32 上传原始字节
//  3. POST /api/ide/v1/commit_resource_upload_result → 提交 success_oids + session_key
//  4. POST /api/ide/v1/get_resource_url         → 尝试换取可访问签名 URL（返回空串不视为失败）
func (c *Client) UploadImage(ctx context.Context, imageURL string) (*UploadedImage, error) {
	if c == nil || c.Store == nil {
		return nil, fmt.Errorf("traectl: UploadImage 需要有效的 Client/Store")
	}
	if err := c.ensureFresh(ctx); err != nil {
		return nil, err
	}
	data, mimeType, ext, err := parseImageInput(ctx, c.client(), imageURL)
	if err != nil {
		return nil, err
	}

	cred, machineID, deviceID := c.Store.Snapshot()
	sum := sha256.Sum256(data)
	cacheKey := cred.UserID + ":" + c.base() + ":" + hex.EncodeToString(sum[:])
	if cached, ok := getCachedUpload(cacheKey); ok {
		cp := cached
		return &cp, nil
	}

	// Step 1: 获取上传凭证与目标地址
	targetName := "img_" + hex.EncodeToString(sum[:8]) + ext
	rawURLResp, status, err := c.uploadJSON(ctx, uploadURLEndpoint, cred, machineID, deviceID, map[string]any{
		"targets": []string{targetName},
	})
	if err != nil {
		return nil, err
	}
	if status < 200 || status >= 300 {
		return nil, &UpstreamError{Status: status, Body: string(rawURLResp), Path: uploadURLEndpoint}
	}
	var urlResp uploadURLResponse
	if err := json.Unmarshal(rawURLResp, &urlResp); err != nil {
		return nil, fmt.Errorf("traectl: 解析上传凭证响应失败: %w", err)
	}
	if len(urlResp.UploadHosts) == 0 || len(urlResp.StoreInfos) == 0 {
		return nil, fmt.Errorf("traectl: 上传凭证响应缺少 upload_hosts 或 store_infos")
	}
	info := urlResp.StoreInfos[0]
	if strings.TrimSpace(info.StoreURI) == "" || strings.TrimSpace(info.Auth) == "" {
		return nil, fmt.Errorf("traectl: 上传凭证响应缺少 store_uri 或 auth")
	}
	scheme := strings.TrimSpace(info.UploadHTTPScheme)
	if scheme == "" {
		scheme = "https"
	}
	host := strings.TrimRight(strings.TrimSpace(urlResp.UploadHosts[0]), "/")
	storeURI := strings.TrimPrefix(strings.TrimSpace(info.StoreURI), "/")
	putURL := fmt.Sprintf("%s://%s/%s", scheme, host, storeURI)

	// Step 2: PUT 原始字节到对象存储
	checksum := fmt.Sprintf("%08x", crc32.ChecksumIEEE(data))
	putReq, err := http.NewRequestWithContext(ctx, http.MethodPut, putURL, bytes.NewReader(data))
	if err != nil {
		return nil, fmt.Errorf("traectl: 构造图片 PUT 请求失败: %w", err)
	}
	putReq.Header.Set("Authorization", info.Auth)
	putReq.Header.Set("Content-CRC32", checksum)
	putReq.Header.Set("Content-Type", "application/octet-stream")

	putResp, err := c.client().Do(putReq)
	if err != nil {
		return nil, &TransportError{Op: "image_put", Err: err}
	}
	putBody, _ := io.ReadAll(io.LimitReader(putResp.Body, 64<<10))
	putResp.Body.Close()
	if putResp.StatusCode < 200 || putResp.StatusCode >= 300 {
		return nil, &UpstreamError{Status: putResp.StatusCode, Body: string(putBody), Path: "image_put"}
	}

	// Step 3: 提交上传结果
	rawCommit, commitStatus, err := c.uploadJSON(ctx, uploadCommitEndpoint, cred, machineID, deviceID, map[string]any{
		"success_oids": []string{info.StoreURI},
		"session_key":  urlResp.SessionKey,
	})
	if err != nil {
		return nil, err
	}
	if commitStatus < 200 || commitStatus >= 300 {
		return nil, &UpstreamError{Status: commitStatus, Body: string(rawCommit), Path: uploadCommitEndpoint}
	}

	// Step 4: 尝试换取可访问签名 URL（best-effort；上游若返回空串则回退 store_uri）
	signedURL := ""
	if rawGet, getStatus, gerr := c.uploadJSON(ctx, resourceURLEndpoint, cred, machineID, deviceID, map[string]any{
		"uri_list": []string{info.StoreURI},
	}); gerr == nil && getStatus >= 200 && getStatus < 300 {
		var gr struct {
			URLMap          map[string]string `json:"url_map"`
			ConvergedURLMap map[string]string `json:"converged_url_map"`
		}
		if json.Unmarshal(rawGet, &gr) == nil {
			if u := strings.TrimSpace(gr.URLMap[info.StoreURI]); u != "" {
				signedURL = u
			} else if u := strings.TrimSpace(gr.ConvergedURLMap[info.StoreURI]); u != "" {
				signedURL = u
			}
		}
	}

	result := UploadedImage{
		URI:        info.StoreURI,
		URL:        signedURL,
		ResourceID: info.OverrideResourceID,
		MimeType:   mimeType,
	}
	putCachedUpload(cacheKey, result)
	return &result, nil
}

// uploadRequestImages 收集并上传 ChatRequest 中所有 image_url 片段，返回 rawURL -> UploadedImage。
func (c *Client) uploadRequestImages(ctx context.Context, req ChatRequest) (map[string]UploadedImage, error) {
	var out map[string]UploadedImage
	for _, m := range req.Messages {
		for _, p := range m.Parts {
			if p.Type != "image_url" {
				continue
			}
			key := strings.TrimSpace(p.ImageURL)
			if key == "" {
				continue
			}
			if out != nil {
				if _, exists := out[key]; exists {
					continue
				}
			}
			img, err := c.UploadImage(ctx, key)
			if err != nil {
				return nil, err
			}
			if out == nil {
				out = map[string]UploadedImage{}
			}
			out[key] = *img
		}
	}
	return out, nil
}
