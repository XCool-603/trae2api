package traectl

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestGetInviteCode(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == pathGetInviteCode {
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{"code":0,"message":"success","data":{"invite_code":"TESTCODE123","invite_url":"https://www.trae.cn/?code=TESTCODE123","reward_credits":200}}`))
			return
		}
		http.NotFound(w, r)
	}))
	defer srv.Close()

	st := testUGStore(srv.URL)
	info, err := st.GetInviteCode(context.Background())
	if err != nil {
		t.Fatalf("GetInviteCode failed: %v", err)
	}
	if info.InviteCode != "TESTCODE123" {
		t.Errorf("InviteCode = %q, want TESTCODE123", info.InviteCode)
	}
	if info.RewardCredits != 200 {
		t.Errorf("RewardCredits = %d, want 200", info.RewardCredits)
	}
}

func TestGetInviteCode403Banned(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusForbidden)
		_, _ = w.Write([]byte(`路由已封禁`))
	}))
	defer srv.Close()

	st := testUGStore(srv.URL)
	_, err := st.GetInviteCode(context.Background())
	if err == nil || !strings.Contains(err.Error(), "已下线或封禁") {
		t.Fatalf("403 应返回明确下线/封禁提示，实际: %v", err)
	}
}

func TestRedeemInviteCode(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == pathRedeemInviteCode {
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{"code":0,"message":"success","data":{"credits":200}}`))
			return
		}
		http.NotFound(w, r)
	}))
	defer srv.Close()

	st := testUGStore(srv.URL)
	res, err := st.RedeemInviteCode(context.Background(), "ABCDEF")
	if err != nil {
		t.Fatalf("RedeemInviteCode error: %v", err)
	}
	if !res.Success {
		t.Errorf("res.Success = false, message = %s", res.Message)
	}
	if res.Credits != 200 {
		t.Errorf("res.Credits = %d, want 200", res.Credits)
	}
}

func TestClaimNewbieBonus(t *testing.T) {
	var seenIDs []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case pathActivityInfo:
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{"commercial_activities":[
				{"Enabled":true,"activity_id":"new_user_credits","activity_type":102,"work_extra":{"eligible":true,"general_credits":1000}},
				{"Enabled":true,"activity_id":"send_message_reward","activity_type":105,"work_extra":{"eligible":true,"general_credits":200}}
			]}`))
			return
		case pathActivityAction:
			raw, _ := io.ReadAll(r.Body)
			var req struct {
				ActivityID string `json:"activity_id"`
			}
			if err := json.Unmarshal(raw, &req); err != nil || req.ActivityID == "" {
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			seenIDs = append(seenIDs, req.ActivityID)
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{"code":0,"message":"success"}`))
			return
		}
		http.NotFound(w, r)
	}))
	defer srv.Close()

	st := testUGStore(srv.URL)
	results, err := st.ClaimNewbieBonus(context.Background())
	if err != nil {
		t.Fatalf("ClaimNewbieBonus error: %v", err)
	}
	if len(results) != 2 {
		t.Fatalf("len(results) = %d, want 2", len(results))
	}
	for _, r := range results {
		if !r.Success || r.Name == "" || r.ActivityKey == "" || r.Credits <= 0 {
			t.Errorf("activity %+v 校验失败", r)
		}
	}
	if strings.Join(seenIDs, ",") != "new_user_credits,send_message_reward" {
		t.Errorf("发送的 activity_id 必须为字符串标识，实际: %v", seenIDs)
	}
}
