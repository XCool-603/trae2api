package traectl

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"hash/crc32"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func newUploadTestStore(t *testing.T, uid string) *Store {
	t.Helper()
	p, ok := ProductByKey("trae-cn")
	if !ok {
		t.Fatal("missing trae-cn product")
	}
	return &Store{
		Product: p,
		Cred: Credentials{
			Token:     "test-jwt",
			UserID:    uid,
			Host:      DefaultUGHost,
			ExpiredAt: formatTraeTime(time.Now().Add(24 * time.Hour)),
		},
		MachineID: "mid-test",
		DeviceID:  "123456789012345",
	}
}

func TestUploadImageFullPipelineAndCache(t *testing.T) {
	pngBytes, _ := base64.StdEncoding.DecodeString("iVBORw0KGgoAAAANSUhEUgAAAAEAAAABCAYAAAAfFcSJAAAADUlEQVR42mP8z8BQDwAEhQGAhKmMIQAAAABJRU5ErkJggg==")
	wantCRC := fmt.Sprintf("%08x", crc32.ChecksumIEEE(pngBytes))
	wantURI := "tos-cn-i-test/cn/app/uid/img.png"
	wantSigned := "https://cdn.example.com/signed/img.png"

	var (
		getURLCalls int32
		putCalls    int32
		commitCalls int32
		resURLCalls int32
		storageSrv  *httptest.Server
	)

	storageSrv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt32(&putCalls, 1)
		if r.Method != http.MethodPut {
			t.Errorf("PUT method = %s want PUT", r.Method)
		}
		if r.URL.Path != "/"+wantURI {
			t.Errorf("PUT path = %s want /%s", r.URL.Path, wantURI)
		}
		if got := r.Header.Get("Authorization"); got != "auth-token-123" {
			t.Errorf("PUT Authorization = %q want auth-token-123", got)
		}
		if got := r.Header.Get("Content-CRC32"); got != wantCRC {
			t.Errorf("PUT Content-CRC32 = %q want %q", got, wantCRC)
		}
		body, _ := io.ReadAll(r.Body)
		if len(body) != len(pngBytes) {
			t.Errorf("PUT body len = %d want %d", len(body), len(pngBytes))
		}
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"success":0}`))
	}))
	defer storageSrv.Close()

	storageHost := strings.TrimPrefix(storageSrv.URL, "http://")

	apiSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case uploadURLEndpoint:
			atomic.AddInt32(&getURLCalls, 1)
			var req struct {
				Targets []string `json:"targets"`
			}
			if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
				t.Errorf("decode targets: %v", err)
			}
			if len(req.Targets) != 1 || !strings.HasSuffix(req.Targets[0], ".png") {
				t.Errorf("unexpected targets: %+v", req.Targets)
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"session_key":  "sess-xyz",
				"upload_hosts": []string{storageHost},
				"store_infos": []map[string]any{
					{
						"auth":                 "auth-token-123",
						"store_uri":            wantURI,
						"override_resource_id": "res-override-1",
						"upload_http_scheme":   "http",
					},
				},
			})
		case uploadCommitEndpoint:
			atomic.AddInt32(&commitCalls, 1)
			var req struct {
				SuccessOIDs []string `json:"success_oids"`
				SessionKey  string   `json:"session_key"`
			}
			if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
				t.Errorf("decode commit: %v", err)
			}
			if len(req.SuccessOIDs) != 1 || req.SuccessOIDs[0] != wantURI || req.SessionKey != "sess-xyz" {
				t.Errorf("unexpected commit body: %+v", req)
			}
			_, _ = w.Write([]byte(`{}`))
		case resourceURLEndpoint:
			atomic.AddInt32(&resURLCalls, 1)
			_, _ = w.Write([]byte(fmt.Sprintf(`{"url_map":{%q:%q}}`, wantURI, wantSigned)))
		default:
			t.Errorf("unexpected path: %s", r.URL.Path)
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer apiSrv.Close()

	cl := &Client{
		Store: newUploadTestStore(t, "test-upload-cache-user-1"),
		Base:  apiSrv.URL,
	}
	dataURL := "data:image/png;base64," + base64.StdEncoding.EncodeToString(pngBytes)

	img1, err := cl.UploadImage(context.Background(), dataURL)
	if err != nil {
		t.Fatalf("UploadImage #1: %v", err)
	}
	if img1.URI != wantURI || img1.URL != wantSigned || img1.ResourceID != "res-override-1" || img1.MimeType != "image/png" {
		t.Fatalf("unexpected img1: %+v", img1)
	}
	if img1.ResourceIDOrURI() != "res-override-1" || img1.BestURL() != wantSigned {
		t.Fatalf("unexpected helpers: id=%s url=%s", img1.ResourceIDOrURI(), img1.BestURL())
	}

	// Second call with identical bytes hits cache and performs zero HTTP requests.
	img2, err := cl.UploadImage(context.Background(), dataURL)
	if err != nil {
		t.Fatalf("UploadImage #2 (cached): %v", err)
	}
	if img2.URI != wantURI || getURLCalls != 1 || putCalls != 1 || commitCalls != 1 || resURLCalls != 1 {
		t.Fatalf("cache miss or bad counts: get=%d put=%d commit=%d res=%d", getURLCalls, putCalls, commitCalls, resURLCalls)
	}
}

func TestUploadImageEmptySignedURLFallsBackToURI(t *testing.T) {
	pngBytes, _ := base64.StdEncoding.DecodeString("iVBORw0KGgoAAAANSUhEUgAAAAEAAAABCAYAAAAfFcSJAAAADUlEQVR42mNk+M9QDwADhgGAWjR9awAAAABJRU5ErkJggg==")
	wantURI := "tos-cn-i-test/cn/app/uid/img2.png"

	storageSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	defer storageSrv.Close()
	storageHost := strings.TrimPrefix(storageSrv.URL, "http://")

	apiSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case uploadURLEndpoint:
			_ = json.NewEncoder(w).Encode(map[string]any{
				"session_key":  "sess-2",
				"upload_hosts": []string{storageHost},
				"store_infos": []map[string]any{
					{"auth": "auth-2", "store_uri": wantURI, "upload_http_scheme": "http"},
				},
			})
		case uploadCommitEndpoint:
			_, _ = w.Write([]byte(`{}`))
		case resourceURLEndpoint:
			_, _ = w.Write([]byte(fmt.Sprintf(`{"url_map":{%q:""}}`, wantURI)))
		}
	}))
	defer apiSrv.Close()

	cl := &Client{Store: newUploadTestStore(t, "test-upload-empty-url-user"), Base: apiSrv.URL}
	img, err := cl.UploadImage(context.Background(), "data:image/png;base64,"+base64.StdEncoding.EncodeToString(pngBytes))
	if err != nil {
		t.Fatalf("UploadImage: %v", err)
	}
	if img.BestURL() != wantURI || img.ResourceIDOrURI() != wantURI {
		t.Fatalf("expected fallback to URI %s, got url=%s id=%s", wantURI, img.BestURL(), img.ResourceIDOrURI())
	}
}

func TestUploadImageRejectsInvalidInputs(t *testing.T) {
	cl := &Client{Store: newUploadTestStore(t, "test-upload-invalid")}
	cases := []struct {
		name string
		url  string
	}{
		{"empty", ""},
		{"unsupported scheme", "ftp://example.com/a.png"},
		{"unsupported mime", "data:image/svg+xml;base64,PHN2Zz4="},
		{"non-base64 data url", "data:image/png,rawbytes"},
		{"bad base64", "data:image/png;base64,!!!"},
	}
	for _, tc := range cases {
		if _, err := cl.UploadImage(context.Background(), tc.url); err == nil {
			t.Errorf("%s: expected error, got nil", tc.name)
		}
	}
}

func TestAgentV3BodyIncludesUploadedImage(t *testing.T) {
	cl := &Client{Store: newUploadTestStore(t, "test-v3-img-user")}
	cred, mid, did := cl.Store.Snapshot()
	dataURL := "data:image/png;base64,AAAA"
	req := ChatRequest{
		Model: "DeepSeek-V4-Flash-Official",
		Messages: []ChatMessage{
			{Role: "user", Parts: []ChatPart{
				{Type: "text", Text: "描述这张图"},
				{Type: "image_url", ImageURL: dataURL},
			}},
		},
	}
	uploaded := map[string]UploadedImage{
		dataURL: {
			URI:        "tos-cn-i-test/a.png",
			URL:        "https://cdn.example.com/a.png",
			ResourceID: "img-id-1",
			MimeType:   "image/png",
		},
	}
	body, _, err := cl.buildAgentV3BodyWithImages(req, cred, mid, did, uploaded)
	if err != nil {
		t.Fatalf("buildAgentV3BodyWithImages: %v", err)
	}
	ui := body["user_input"].(map[string]any)
	msgs := ui["messages"].([]any)
	if len(msgs) != 2 {
		t.Fatalf("expected 2 user_input messages (text + image_url), got %d: %+v", len(msgs), msgs)
	}
	imgMsg := msgs[1].(map[string]any)
	if imgMsg["type"] != "image_url" || imgMsg["image_id"] != "img-id-1" {
		t.Fatalf("unexpected image message: %+v", imgMsg)
	}
	if u := imgMsg["image_url"].(map[string]any)["url"]; u != "https://cdn.example.com/a.png" {
		t.Fatalf("unexpected image_url.url: %v", u)
	}
}

func TestChatBodyIncludesUploadedImage(t *testing.T) {
	cl := &Client{Store: newUploadTestStore(t, "test-chat-img-user")}
	dataURL := "data:image/png;base64,AAAA"
	req := ChatRequest{
		Model: "DeepSeek-V4-Flash-Official",
		Messages: []ChatMessage{
			{Role: "user", Parts: []ChatPart{
				{Type: "text", Text: "看图"},
				{Type: "image_url", ImageURL: dataURL},
			}},
		},
	}
	uploaded := map[string]UploadedImage{
		dataURL: {
			URI:      "tos-cn-i-test/b.png",
			URL:      "https://cdn.example.com/b.png",
			MimeType: "image/png",
		},
	}
	b, err := cl.buildBodyWithImages(req, uploaded)
	if err != nil {
		t.Fatalf("buildBodyWithImages: %v", err)
	}
	if len(b.Messages) != 1 || len(b.Messages[0].Content) != 2 {
		t.Fatalf("unexpected content len: %+v", b.Messages)
	}
	part := b.Messages[0].Content[1]
	if part.Type != "image_url" || !strings.Contains(string(part.Value), "tos-cn-i-test/b.png") {
		t.Fatalf("unexpected image part: %+v", part)
	}
}
