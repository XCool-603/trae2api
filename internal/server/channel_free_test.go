package server

import (
	"testing"

	"trae2api/internal/pool"
	"trae2api/internal/realm"
	"trae2api/internal/traectl"
)

// TestModelEntriesFilteredFree 钉住「free 账号只列免费模型」的过滤逻辑。
func TestModelEntriesFilteredFree(t *testing.T) {
	ch := &Channel{Realm: realm.Trae, Catalog: &traectl.Catalog{Models: []traectl.Model{
		{ID: "free-1", ConsumptionRate: 0, FeeModelLevel: 0},                         // 0 倍率 → 免费
		{ID: "paid-1", ConsumptionRate: 0.5, FeeModelLevel: 2},                       // 付费
		{ID: "tagged", ConsumptionRate: 0.7, FeeModelLevel: 2, Tags: []string{"限免"}}, // 标签 → 免费
	}}}

	if got := len(ch.ModelEntriesFiltered(false)); got != 3 {
		t.Fatalf("不过滤时应返回 3 个模型，实际 %d", got)
	}
	free := ch.ModelEntriesFiltered(true)
	if len(free) != 2 {
		t.Fatalf("free 过滤后应剩 2 个模型，实际 %d: %v", len(free), free)
	}
	ids := map[string]bool{}
	for _, e := range free {
		ids[e["id"].(string)] = true
	}
	if ids["trae:paid-1"] {
		t.Error("付费模型不应出现在 free 过滤结果里")
	}
	if !ids["trae:free-1"] || !ids["trae:tagged"] {
		t.Errorf("免费模型被漏掉: %v", ids)
	}

	// 配置里显式列了 free_models 时以配置为准
	ch.freeModels = map[string]bool{"paid-1": true}
	free = ch.ModelEntriesFiltered(true)
	if len(free) != 1 || free[0]["id"] != "trae:paid-1" {
		t.Errorf("free_models 覆盖不生效: %v", free)
	}
}

// TestModelEntriesFreeFallbackWhenEmpty 过滤后一个都不剩时必须退回全部。
func TestModelEntriesFreeFallbackWhenEmpty(t *testing.T) {
	ch := &Channel{Realm: realm.Trae, Catalog: &traectl.Catalog{Models: []traectl.Model{
		{ID: "paid-1", ConsumptionRate: 0.5, FeeModelLevel: 2},
	}}}
	if got := len(ch.ModelEntriesFiltered(true)); got != 1 {
		t.Errorf("没有免费模型时应退回全部（1 个），实际 %d —— 空清单会让客户端没法用", got)
	}
}

// TestFreeTierOnly 账号档位对 /v1/models 过滤开关的影响。
func TestFreeTierOnly(t *testing.T) {
	p := pool.New(pool.Options{})
	a := &pool.Account{UID: "a1", Realm: "trae"}
	p.Add(a)
	s := &Server{channels: map[string]*Channel{
		"trae": {Realm: "trae", accounts: map[string]*pool.Account{"a1": a}},
	}}

	if s.freeTierOnly() {
		t.Error("档位未知时不应过滤（还没刷过额度就砍清单不可接受）")
	}
	p.SetPlan("a1", "free")
	if !s.freeTierOnly() {
		t.Error("全部账号都是 free 时应只列免费模型")
	}
	p.SetPlan("a1", "paid")
	if s.freeTierOnly() {
		t.Error("有 paid 账号时应列全部模型")
	}
}
