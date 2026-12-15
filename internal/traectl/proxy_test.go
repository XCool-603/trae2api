package traectl

import (
	"context"
	"net/http"
	"net/http/httptest"
	"net/url"
	"sync/atomic"
	"testing"
)

// TestProxyConfiguration 验证全局与自定义代理 URL 解析。
func TestProxyConfiguration(t *testing.T) {
	oldGlobal := GlobalProxy()
	defer SetGlobalProxy(oldGlobal)

	SetGlobalProxy("http://127.0.0.1:8888")
	if got := GlobalProxy(); got != "http://127.0.0.1:8888" {
		t.Fatalf("GlobalProxy() = %q, want http://127.0.0.1:8888", got)
	}

	fn := proxyFuncFor("")
	req, _ := http.NewRequest(http.MethodGet, "https://api.trae.cn/test", nil)
	u, err := fn(req)
	if err != nil {
		t.Fatalf("proxyFuncFor err: %v", err)
	}
	if u == nil || u.String() != "http://127.0.0.1:8888" {
		t.Errorf("got proxy %v, want http://127.0.0.1:8888", u)
	}

	// 账号单独指定代理优先于全局
	fnSpecific := proxyFuncFor("socks5://127.0.0.1:1080")
	uSpecific, err := fnSpecific(req)
	if err != nil {
		t.Fatalf("proxyFuncFor specific err: %v", err)
	}
	if uSpecific == nil || uSpecific.String() != "socks5://127.0.0.1:1080" {
		t.Errorf("got proxy %v, want socks5://127.0.0.1:1080", uSpecific)
	}
}

// TestPerAccountProxyRouting 验证 Store 与 Client 实际走指定的代理服务器。
func TestPerAccountProxyRouting(t *testing.T) {
	var proxyHit atomic.Int32

	// 起一个模拟 HTTP 代理服务器
	proxyServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		proxyHit.Add(1)
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"code":0,"data":{"credits":888}}`))
	}))
	defer proxyServer.Close()

	// 构造绑定该代理的 Store
	s := &Store{
		Product: Product{Key: "trae-cn", Label: "Trae CN"},
		Cred: Credentials{
			Token:  "test-token",
			UserID: "12345",
			Host:   proxyServer.URL,
		},
		proxy: proxyServer.URL,
	}

	if s.Proxy() != proxyServer.URL {
		t.Fatalf("s.Proxy() = %q want %q", s.Proxy(), proxyServer.URL)
	}

	// 额度查询应通过代理发送并命中
	req, _ := http.NewRequestWithContext(context.Background(), http.MethodPost, proxyServer.URL+"/test", nil)
	cl := s.httpClient()
	resp, err := cl.Do(req)
	if err != nil {
		t.Fatalf("cl.Do: %v", err)
	}
	_ = resp.Body.Close()

	if proxyHit.Load() == 0 {
		t.Error("请求未命中指定代理")
	}

	// 验证同代理 Client 复用
	cl2 := proxyChatClient(proxyServer.URL)
	cl3 := proxyChatClient(proxyServer.URL)
	if cl2 != cl3 {
		t.Error("相同代理的客户端应该复用连接池")
	}
}

// TestEnvProxyWithCNDirect 验证环境变量 HTTP_PROXY 会正常代理国际版，但自动跳过 Trae CN 国内专属域名，
// 避免容器/系统全局代理误把国内请求发到海外 IP 而触发上游 4011 风控/限流。
func TestEnvProxyWithCNDirect(t *testing.T) {
	oldGlobal := GlobalProxy()
	SetGlobalProxy("")
	defer SetGlobalProxy(oldGlobal)

	oldEnvProxy := envProxyFunc
	proxyURL, _ := url.Parse("http://127.0.0.1:7897")
	envProxyFunc = func(*http.Request) (*url.URL, error) { return proxyURL, nil }
	defer func() { envProxyFunc = oldEnvProxy }()

	fn := proxyFuncFor("")
	for _, tc := range []struct {
		url       string
		wantProxy bool
	}{
		{"https://trae-api-cn.mchost.guru/api/agent/v3/llm_utils_chat", false},
		{"https://api.trae.cn/trae/api/v2/pay/ide_user_ent_usage", false},
		{"https://www.trae.cn/login", false},
		{"https://core-normal.trae.ai/api/agent/v3/llm_utils_chat", true},
		{"https://api.github.com/repos/foo/bar", true},
	} {
		req, _ := http.NewRequest(http.MethodPost, tc.url, nil)
		u, err := fn(req)
		if err != nil {
			t.Fatalf("proxyFuncFor(%s) err: %v", tc.url, err)
		}
		if tc.wantProxy && (u == nil || u.String() != proxyURL.String()) {
			t.Errorf("%s 应走环境代理 %s，实际 %v", tc.url, proxyURL, u)
		}
		if !tc.wantProxy && u != nil {
			t.Errorf("%s 应默认直连绕过环境代理，实际走 %s", tc.url, u.String())
		}
	}
}
