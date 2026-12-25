package server

import (
	"os"
	"path/filepath"
	"testing"

	"trae2api/internal/config"
	"trae2api/internal/pool"
	"trae2api/internal/realm"
)

func boolPtr(v bool) *bool { return &v }

func TestAssignProxyPoolBothRealmsAndSpecificPools(t *testing.T) {
	cfg := config.Default()
	cfg.Trae.CNProxyPool = []string{"socks5://cn-1:1080", "socks5://cn-2:1080"}
	cfg.Trae.IntlProxyPool = []string{"socks5://warp-1:1080", "socks5://warp-2:1080", "socks5://warp-3:1080"}

	p := pool.New(pool.Options{})
	c1 := &pool.Account{UID: "trae-cn-1", Realm: realm.Trae}
	c2 := &pool.Account{UID: "trae-cn-2", Realm: realm.Trae}
	i1 := &pool.Account{UID: "trae-intl-1", Realm: realm.TraeIntl}
	i2 := &pool.Account{UID: "trae-intl-2", Realm: realm.TraeIntl}
	i3 := &pool.Account{UID: "trae-intl-3", Realm: realm.TraeIntl}
	for _, a := range []*pool.Account{c1, c2, i1, i2, i3} {
		p.Add(a)
	}

	s := &Server{
		cfg:  cfg,
		pool: p,
		channels: map[string]*Channel{
			realm.Trae:     {Realm: realm.Trae, accounts: map[string]*pool.Account{c1.UID: c1, c2.UID: c2}},
			realm.TraeIntl: {Realm: realm.TraeIntl, accounts: map[string]*pool.Account{i1.UID: i1, i2.UID: i2, i3.UID: i3}},
		},
	}

	if n := s.assignProxyPool(); n != 5 {
		t.Fatalf("assigned = %d want 5", n)
	}
	if c1.Proxy != "socks5://cn-1:1080" || c2.Proxy != "socks5://cn-2:1080" {
		t.Fatalf("unexpected CN assignments: c1=%s c2=%s", c1.Proxy, c2.Proxy)
	}
	if i1.Proxy != "socks5://warp-1:1080" || i2.Proxy != "socks5://warp-2:1080" || i3.Proxy != "socks5://warp-3:1080" {
		t.Fatalf("unexpected Intl assignments: i1=%s i2=%s i3=%s", i1.Proxy, i2.Proxy, i3.Proxy)
	}
}

func TestAssignProxyPoolSharedFallbackForBothRealms(t *testing.T) {
	cfg := config.Default()
	cfg.Trae.ProxyPool = []string{"socks5://shared-1:1080", "socks5://shared-2:1080"}

	p := pool.New(pool.Options{})
	c1 := &pool.Account{UID: "trae-cn-1", Realm: realm.Trae}
	i1 := &pool.Account{UID: "trae-intl-1", Realm: realm.TraeIntl}
	p.Add(c1)
	p.Add(i1)

	s := &Server{
		cfg:  cfg,
		pool: p,
		channels: map[string]*Channel{
			realm.Trae:     {Realm: realm.Trae, accounts: map[string]*pool.Account{c1.UID: c1}},
			realm.TraeIntl: {Realm: realm.TraeIntl, accounts: map[string]*pool.Account{i1.UID: i1}},
		},
	}

	if n := s.assignProxyPool(); n != 2 {
		t.Fatalf("assigned = %d want 2", n)
	}
	if c1.Proxy != "socks5://shared-1:1080" || i1.Proxy != "socks5://shared-1:1080" {
		t.Fatalf("expected shared fallback assignment, got cn=%s intl=%s", c1.Proxy, i1.Proxy)
	}
}

func TestAssignProxyPoolPreservesManualAndWrapsEvenly(t *testing.T) {
	cfg := config.Default()
	cfg.Trae.ProxyPool = []string{
		"socks5://p1:1080",
		"socks5://p2:1080",
	}

	p := pool.New(pool.Options{})
	i1 := &pool.Account{UID: "trae-intl-1", Realm: realm.TraeIntl, Proxy: "socks5://p1:1080"}
	i2 := &pool.Account{UID: "trae-intl-2", Realm: realm.TraeIntl}
	i3 := &pool.Account{UID: "trae-intl-3", Realm: realm.TraeIntl}
	i4 := &pool.Account{UID: "trae-intl-4", Realm: realm.TraeIntl}
	for _, a := range []*pool.Account{i1, i2, i3, i4} {
		p.Add(a)
	}

	s := &Server{
		cfg:  cfg,
		pool: p,
		channels: map[string]*Channel{
			realm.TraeIntl: {Realm: realm.TraeIntl, accounts: map[string]*pool.Account{
				i1.UID: i1, i2.UID: i2, i3.UID: i3, i4.UID: i4,
			}},
		},
	}

	if n := s.assignProxyPool(); n != 3 {
		t.Fatalf("assigned = %d want 3", n)
	}
	if i1.Proxy != "socks5://p1:1080" {
		t.Fatalf("manual proxy overwritten: %s", i1.Proxy)
	}
	counts := map[string]int{}
	for _, a := range []*pool.Account{i1, i2, i3, i4} {
		counts[a.Proxy]++
	}
	if counts["socks5://p1:1080"] != 2 || counts["socks5://p2:1080"] != 2 {
		t.Fatalf("expected balanced 2/2 distribution, got %+v", counts)
	}

	// 新导入第 5 个账号：自动选当前最少使用（并列取 p1）
	i5 := &pool.Account{UID: "trae-intl-5", Realm: realm.TraeIntl}
	p.Add(i5)
	s.channels[realm.TraeIntl].accounts[i5.UID] = i5
	if got := s.assignProxyForAccount(i5); got != "socks5://p1:1080" {
		t.Fatalf("assignProxyForAccount = %q want socks5://p1:1080", got)
	}
}

func TestAssignProxyPoolDisabled(t *testing.T) {
	cfg := config.Default()
	cfg.Trae.ProxyPool = []string{"socks5://p1:1080"}
	cfg.Trae.ProxyPoolAutoAssign = boolPtr(false)
	i1 := &pool.Account{UID: "trae-intl-1", Realm: realm.TraeIntl}
	s := &Server{
		cfg: cfg,
		channels: map[string]*Channel{
			realm.TraeIntl: {Realm: realm.TraeIntl, accounts: map[string]*pool.Account{i1.UID: i1}},
		},
	}
	if n := s.assignProxyPool(); n != 0 || i1.Proxy != "" {
		t.Fatalf("disabled proxy_pool should not assign: n=%d proxy=%q", n, i1.Proxy)
	}
}

func TestConfigValidateProxyPools(t *testing.T) {
	cases := []struct {
		name string
		body string
	}{
		{"proxy_pool", `{"trae":{"proxy_pool":["ftp://bad:1080"]}}`},
		{"cn_proxy_pool", `{"trae":{"cn_proxy_pool":["ftp://bad:1080"]}}`},
		{"intl_proxy_pool", `{"trae":{"intl_proxy_pool":["ftp://bad:1080"]}}`},
	}
	for _, tc := range cases {
		p := filepath.Join(t.TempDir(), "cfg.json")
		if err := os.WriteFile(p, []byte(tc.body), 0o600); err != nil {
			t.Fatal(err)
		}
		if _, err := config.Load(p); err == nil {
			t.Errorf("%s: expected config.Load error for invalid proxy URL", tc.name)
		}
	}
}

func TestConfigLoadsProxyPoolsFromEnv(t *testing.T) {
	t.Setenv("TRAE2API_PROXY_POOL", "socks5://shared-1:1080,socks5://shared-2:1080")
	t.Setenv("TRAE2API_CN_PROXY_POOL", "socks5://cn-1:1080")
	t.Setenv("TRAE2API_INTL_PROXY_POOL", "socks5://warp-1:1080, socks5://warp-2:1080")
	p := filepath.Join(t.TempDir(), "cfg.json")
	if err := os.WriteFile(p, []byte(`{}`), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, err := config.Load(p)
	if err != nil {
		t.Fatalf("config.Load: %v", err)
	}
	if len(cfg.Trae.ProxyPool) != 2 || len(cfg.Trae.CNProxyPool) != 1 || len(cfg.Trae.IntlProxyPool) != 2 {
		t.Fatalf("unexpected env pools: shared=%v cn=%v intl=%v", cfg.Trae.ProxyPool, cfg.Trae.CNProxyPool, cfg.Trae.IntlProxyPool)
	}
}
