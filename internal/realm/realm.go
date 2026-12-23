// Package realm 定义 Trae2Api 的模型域（realm）。
//
// 2026-12 起把原来的 4 个域（trae / solo / trae-intl / solo-intl）合并成 2 个：
//
//	trae       国内（Trae CN + TRAE SOLO CN 合并）
//	trae-intl  国外（Trae 国际版 + TRAE SOLO 国际版合并）
//
// 为什么合并：trae 与 solo 本来就是**同一套账号、同一个额度池、同一个上游 host**，
// 差别只有凭据目录、function 字段与服务端下发的模型清单（见 traectl.Products）。
// 把它们拆成两个前缀只会让用户困惑（"我该用 trae: 还是 solo:"），
// 真正需要区分的是**国内还是国外**（两套账号体系、两个上游）。
//
// 合并后一个域内可能有多个产品：模型目录合并（按模型 ID 去重），
// 账号池合并，请求时按模型自己的 Function 池选 function 字段。
package realm

import "strings"

const (
	// Trae 国内版（trae-cn + solo-cn）。
	Trae = "trae"
	// TraeIntl 国际版（trae-intl + solo-intl）。
	TraeIntl = "trae-intl"

	// Solo / SoloIntl 是历史别名：旧的模型名前缀 `solo:` / `solo-intl:`
	// 仍然能解析（都落到对应的国家域），但 /v1/models 只列两个规范域。
	Solo     = "solo"
	SoloIntl = "solo-intl"
)

// ordered 规范域的稳定顺序（用于控制台/指标列展示，保证输出确定性）。
var ordered = []string{Trae, TraeIntl}

// alias 把历史前缀映射到规范域。
var alias = map[string]string{
	Solo:     Trae,
	SoloIntl: TraeIntl,
}

// known 已登记的前缀（含历史别名，精确匹配）。
var known = map[string]struct{}{
	Trae:     {},
	TraeIntl: {},
	Solo:     {},
	SoloIntl: {},
}

// Known 报告 r 是否为已登记的域（**精确匹配**：不裁剪空白、不归一大小写）。
//
// 精确匹配是刻意的：模型名前缀解析必须区分 "trae:xxx" 与 " trae:xxx" ——
// 后者是含冒号的裸模型名，不该被剥离。历史别名也算 Known（否则旧前缀会被
// 当成"未知域"直接 400）。
func Known(r string) bool {
	_, ok := known[r]
	return ok
}

// Canonical 把前缀归一成规范域（别名 → 规范域；未知前缀原样返回）。
func Canonical(r string) string {
	if c, ok := alias[r]; ok {
		return c
	}
	return r
}

// All 返回全部**规范**域（稳定顺序的副本）。
func All() []string {
	return append([]string(nil), ordered...)
}

// Normalize 归一化：已登记的域（含别名）映射到规范域，其余（含空串）回落 Trae。
func Normalize(r string) string {
	r = strings.TrimSpace(r)
	if c, ok := alias[r]; ok {
		return c
	}
	if Known(r) {
		return r
	}
	return Trae
}

// ResolveModel 解析模型名前缀协议："[realm:]model"。
//
// 取第一个 ":"，前段是已登记的 realm（含历史别名）才剥离；否则视为裸名，
// realm=默认域。返回的 realm 一律是规范域。大小写敏感。
func ResolveModel(model string) (r, bare string) {
	idx := strings.IndexByte(model, ':')
	if idx < 0 {
		return Trae, model
	}
	prefix := model[:idx]
	if !Known(prefix) {
		return Trae, model
	}
	return Canonical(prefix), model[idx+1:]
}
