package update

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestUpdateCommand(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/admin/system/update/check":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"supported":  true,
				"current":    "0.2.7",
				"latest":     "0.2.8",
				"has_update": true,
				"auto_apply": false,
			})
		case "/admin/system/update/apply":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"ok":      true,
				"version": "0.2.8",
				"message": "已成功更新至 0.2.8",
			})
		case "/admin/system/update/config":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"ok":         true,
				"auto_apply": true,
				"message":    "已开启后台自动检查并静默升级",
			})
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	if code := Run([]string{"-url", srv.URL, "-json"}); code != 0 {
		t.Fatalf("update check exit=%d", code)
	}
	if code := Run([]string{"-url", srv.URL, "-auto=true", "-json"}); code != 0 {
		t.Fatalf("update -auto=true exit=%d", code)
	}
	if code := Run([]string{"-url", srv.URL, "-apply", "-json"}); code != 0 {
		t.Fatalf("update -apply exit=%d", code)
	}
}
