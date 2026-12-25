package server

import (
	"sort"
	"strings"

	"trae2api/internal/pool"
	"trae2api/internal/realm"
	"trae2api/internal/traectl"
)

func dedupProxies(list []string) []string {
	seen := make(map[string]bool, len(list))
	out := make([]string, 0, len(list))
	for _, raw := range list {
		p := strings.TrimSpace(raw)
		if p == "" || seen[p] {
			continue
		}
		seen[p] = true
		out = append(out, p)
	}
	return out
}

// proxyPoolForRealm 返回指定域（trae / trae-intl）适用的自动分配代理池。
// 优先级：域专属池（cn_proxy_pool / intl_proxy_pool） > 通用池（proxy_pool）。
func (s *Server) proxyPoolForRealm(realmKey string) []string {
	if s == nil || s.cfg == nil || !s.cfg.ProxyPoolAutoAssignOn() {
		return nil
	}
	switch realmKey {
	case realm.Trae:
		if p := dedupProxies(s.cfg.Trae.CNProxyPool); len(p) > 0 {
			return p
		}
	case realm.TraeIntl:
		if p := dedupProxies(s.cfg.Trae.IntlProxyPool); len(p) > 0 {
			return p
		}
	default:
		return nil
	}
	return dedupProxies(s.cfg.Trae.ProxyPool)
}

// pickLeastUsedProxy 从代理池中选择当前分配数量最少的代理（并列时按池顺序）。
func pickLeastUsedProxy(poolURLs []string, usage map[string]int) string {
	best := poolURLs[0]
	bestCount := usage[best]
	for _, u := range poolURLs[1:] {
		if usage[u] < bestCount {
			best = u
			bestCount = usage[u]
		}
	}
	return best
}

// realmProxyUsage 统计指定域内账号已占用的代理池分布。
func (s *Server) realmProxyUsage(realmKey string, poolURLs []string) map[string]int {
	inPool := make(map[string]bool, len(poolURLs))
	usage := make(map[string]int, len(poolURLs))
	for _, u := range poolURLs {
		inPool[u] = true
		usage[u] = 0
	}
	ch, ok := s.channels[realmKey]
	if !ok || ch == nil {
		return usage
	}
	for _, a := range ch.Accounts() {
		if a == nil {
			continue
		}
		p := strings.TrimSpace(a.Proxy)
		if inPool[p] {
			usage[p]++
		}
	}
	return usage
}

// assignProxyPool 在启动时为国内版（trae）和国际版（trae-intl）中未绑定代理的账号自动均衡分配出口代理。
//
// 设计原则：
//   - 同时覆盖 trae（CN）与 trae-intl（Intl）两个版本域；
//   - 域专属池（cn_proxy_pool / intl_proxy_pool）优先于通用池（proxy_pool）；
//   - 保留已手动绑定代理的账号，不覆盖用户配置；
//   - 按 UID 排序 + 最少使用策略，确保重启后分配结果稳定且负载均衡；
//   - 快照模式下将分配结果持久化。
func (s *Server) assignProxyPool() int {
	assigned := 0
	for _, rk := range []string{realm.Trae, realm.TraeIntl} {
		poolURLs := s.proxyPoolForRealm(rk)
		if len(poolURLs) == 0 {
			continue
		}
		ch, ok := s.channels[rk]
		if !ok || ch == nil {
			continue
		}
		usage := s.realmProxyUsage(rk, poolURLs)
		var pending []*pool.Account
		for _, a := range ch.Accounts() {
			if a == nil || strings.TrimSpace(a.Proxy) != "" {
				continue
			}
			pending = append(pending, a)
		}
		sort.Slice(pending, func(i, j int) bool {
			return pending[i].UID < pending[j].UID
		})
		for _, a := range pending {
			chosen := pickLeastUsedProxy(poolURLs, usage)
			a.SetProxy(chosen)
			if s.pool != nil {
				s.pool.SetProxy(a.UID, chosen)
			}
			if a.Store != nil && a.Store.Mode() == traectl.ModeSnapshot {
				_ = a.Store.Save()
			}
			usage[chosen]++
			assigned++
			s.logf("INFO: 自动为 [%s] 账号 %s 分配出口代理: %s", rk, a.UID, chosen)
		}
	}
	return assigned
}

// assignProxyForAccount 在导入单个新账号时自动为其所属域分配最少使用代理。
func (s *Server) assignProxyForAccount(a *pool.Account) string {
	if a == nil || strings.TrimSpace(a.Proxy) != "" {
		return ""
	}
	poolURLs := s.proxyPoolForRealm(a.Realm)
	if len(poolURLs) == 0 {
		return ""
	}
	usage := s.realmProxyUsage(a.Realm, poolURLs)
	chosen := pickLeastUsedProxy(poolURLs, usage)
	a.SetProxy(chosen)
	if s.pool != nil {
		s.pool.SetProxy(a.UID, chosen)
	}
	if a.Store != nil && a.Store.Mode() == traectl.ModeSnapshot {
		_ = a.Store.Save()
	}
	s.logf("INFO: 自动为新导入 [%s] 账号 %s 分配出口代理: %s", a.Realm, a.UID, chosen)
	return chosen
}
