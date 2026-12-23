package traectl

import (
	"crypto/aes"
	"crypto/cipher"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"strings"
	"testing"
)

// decryptAgentV3 是 agentV3Encrypt 的逆运算（仅测试用）。
func decryptAgentV3(t *testing.T, body, pin, ts string) []byte {
	t.Helper()
	key, err := agentV3Key(agentV3BaseKeyHex, mustHex(t, pin))
	if err != nil {
		t.Fatalf("derive key: %v", err)
	}
	blob, err := base64.StdEncoding.DecodeString(body)
	if err != nil {
		t.Fatalf("base64: %v", err)
	}
	if len(blob) < 12+16 {
		t.Fatalf("密文太短: %d", len(blob))
	}
	block, err := aes.NewCipher(key)
	if err != nil {
		t.Fatal(err)
	}
	gcm, err := cipher.NewGCM(block)
	if err != nil {
		t.Fatal(err)
	}
	plain, err := gcm.Open(nil, blob[:12], blob[12:], []byte(ts))
	if err != nil {
		t.Fatalf("解密失败（AAD/密钥不对）: %v", err)
	}
	return plain
}

func mustHex(t *testing.T, s string) []byte {
	t.Helper()
	b, err := hex.DecodeString(s)
	if err != nil || len(b) != 8 {
		t.Fatalf("pin 必须是 8 字节 hex: %q", s)
	}
	return b
}

// TestAgentV3EncryptRoundTrip 钉住 masticate 的密钥派生与 AAD 用法。
func TestAgentV3EncryptRoundTrip(t *testing.T) {
	plain := []byte(`{"a":1,"中文":"你好"}`)
	body, pin, ts, err := agentV3Encrypt(plain, agentV3BaseKeyHex)
	if err != nil {
		t.Fatalf("encrypt: %v", err)
	}
	if len(pin) != 16 {
		t.Errorf("x-request-pin 应为 16 个 hex 字符，实际 %q", pin)
	}
	// 两次加密的 pin/nonce 必须不同（都是随机）
	_, pin2, _, _ := agentV3Encrypt(plain, agentV3BaseKeyHex)
	if pin == pin2 {
		t.Error("两次加密的 pin 相同 —— salt 没随机")
	}
	got := decryptAgentV3(t, body, pin, ts)
	if string(got) != string(plain) {
		t.Errorf("明文不符: %q", got)
	}
	// 大小写/长度：key 必须 32 字节
	if _, _, _, err := agentV3Encrypt(plain, "zz"); err == nil {
		t.Error("非法基础密钥应报错")
	}
}

// TestBuildAgentV3Body 检查 create_agent_task 的关键字段。
func TestBuildAgentV3Body(t *testing.T) {
	c := &Client{}
	cred := Credentials{Token: "tok-123", UserID: "uid-1"}
	req := ChatRequest{
		Model: "deepseek-v4.1-flash",
		Messages: []ChatMessage{
			{Role: "system", Parts: []ChatPart{{Type: "text", Text: "你是助手"}}},
			{Role: "user", Parts: []ChatPart{{Type: "text", Text: "你好"}}},
		},
		Tools: []Tool{{
			Name:        "get_weather",
			Description: "查天气",
			Parameters:  json.RawMessage(`{"type":"object","properties":{"city":{"type":"string"}}}`),
		}},
		ToolChoice: "auto",
	}
	body, declared, err := c.buildAgentV3Body(req, cred, "mid-1234", "123456789012345")
	if err != nil {
		t.Fatalf("build: %v", err)
	}
	if body["function"] != "solo_agent" || body["agent_type"] != "solo_agent" {
		t.Errorf("function/agent_type 不对: %v %v", body["function"], body["agent_type"])
	}
	if body["model_name"] != "deepseek-v4.1-flash" || body["config_name"] != "deepseek-v4.1-flash" {
		t.Errorf("model_name/config_name 不对: %v %v", body["model_name"], body["config_name"])
	}
	if body["mode_type"] != 2 || body["agent_version"] != "v3" || body["is_solo_mode"] != true {
		t.Errorf("agent 标记不对: mode=%v ver=%v solo=%v", body["mode_type"], body["agent_version"], body["is_solo_mode"])
	}
	if body["device_id"] != "123456789012345" {
		t.Errorf("device_id 应为 15 位数字设备号，实际 %v", body["device_id"])
	}
	// query 必须是 JSON **字符串**，不是对象
	q, ok := body["query"].(string)
	if !ok {
		t.Fatalf("query 应为 JSON 字符串，实际 %T", body["query"])
	}
	if !strings.Contains(q, `"type":"text"`) || !strings.Contains(q, "你好") {
		t.Errorf("query 内容不对: %s", q)
	}
	// 系统提示进 raw_rules
	rules, _ := body["raw_rules"].([]any)
	if len(rules) != 1 {
		t.Fatalf("raw_rules 应有 1 条系统提示，实际 %d", len(rules))
	}
	// 工具进 mcp_tool_list / mcp_tool_name
	servers, _ := body["mcp_tool_list"].([]agentV3ToolServer)
	if len(servers) != 1 || len(servers[0].Tools) != 1 {
		t.Fatalf("mcp_tool_list 不对: %+v", body["mcp_tool_list"])
	}
	if servers[0].Tools[0].Name != "get_weather" || servers[0].Tools[0].InputSchema == "" {
		t.Errorf("工具规格不对: %+v", servers[0].Tools[0])
	}
	names, _ := body["mcp_tool_name"].(map[string][]string)
	if len(names["client"]) != 1 || names["client"][0] != "get_weather" {
		t.Errorf("mcp_tool_name 不对: %+v", names)
	}
	if len(declared) != 1 || declared[0] != "get_weather" {
		t.Errorf("declared 不对: %v", declared)
	}
	// extra 里是 auth_token（明文 token，不是 Bearer）
	extra, _ := body["extra"].(map[string]any)
	if extra["auth_token"] != "tok-123" || extra["user_scope"] != "marscode" {
		t.Errorf("extra 不对: %+v", extra)
	}
	// conversation_id 稳定：同一账号 + 同一首条 user 文本 → 相同
	body2, _, _ := c.buildAgentV3Body(req, cred, "mid-1234", "123456789012345")
	if body["conversation_id"] != body2["conversation_id"] {
		t.Error("conversation_id 应当稳定（同一会话）")
	}
}

const sampleAgentV3SSE = `event: thought
data: {"reasoning_content":"先想一下"}

event: output
data: {"response":"你好"}

event: output
data: {"response":"，世界"}

event: token_usage
data: {"prompt_tokens":12,"completion_tokens":3,"total_tokens":15}

event: turn_completion
data: {"task_completion":true,"finish_reason":"end_turn"}
`

// TestConsumeAgentV3Text 检查 agent-v3 的 SSE 方言解析。
func TestConsumeAgentV3Text(t *testing.T) {
	c := &Client{}
	var content, reasoning strings.Builder
	var finish string
	var usage *Usage
	err := c.consumeAgentV3(strings.NewReader(sampleAgentV3SSE), nil, func(d Delta) error {
		content.WriteString(d.Content)
		reasoning.WriteString(d.Reasoning)
		if d.FinishReason != "" {
			finish = d.FinishReason
		}
		if d.Usage != nil {
			usage = d.Usage
		}
		return nil
	})
	if err != nil {
		t.Fatalf("consume: %v", err)
	}
	if content.String() != "你好，世界" {
		t.Errorf("content = %q", content.String())
	}
	if reasoning.String() != "先想一下" {
		t.Errorf("reasoning = %q", reasoning.String())
	}
	if finish != "stop" {
		t.Errorf("finish = %q, want stop（end_turn 应映射为 stop）", finish)
	}
	if usage == nil || usage.PromptTokens != 12 || usage.CompletionTokens != 3 || usage.TotalTokens != 15 {
		t.Errorf("usage = %+v", usage)
	}
}

const sampleAgentV3ToolSSE = `event: tool_call
data: {"toolcall_id":"call_1","tool_name":"run_mcp","arguments":"{\"server_name\":\"client\",\"tool_name\":\"client_get_weather\",\"args\":{\"city\":\"北"}

event: tool_call
data: {"toolcall_id":"call_1","tool_name":"run_mcp","arguments":"京\"}}"}

event: turn_completion
data: {"task_completion":true,"finish_reason":"tool_use"}
`

// TestConsumeAgentV3ToolRunMCP 检查 run_mcp 还原 + 分片合并。
func TestConsumeAgentV3ToolRunMCP(t *testing.T) {
	c := &Client{}
	var calls []ToolCallDelta
	var finish string
	declared := []string{"get_weather"}
	err := c.consumeAgentV3(strings.NewReader(sampleAgentV3ToolSSE), declared, func(d Delta) error {
		calls = append(calls, d.ToolCalls...)
		if d.FinishReason != "" {
			finish = d.FinishReason
		}
		return nil
	})
	if err != nil {
		t.Fatalf("consume: %v", err)
	}
	if len(calls) != 1 {
		t.Fatalf("应有 1 个工具调用，实际 %d: %+v", len(calls), calls)
	}
	if calls[0].Name != "get_weather" {
		t.Errorf("run_mcp 应还原成 get_weather，实际 %q", calls[0].Name)
	}
	if calls[0].Args != `{"city":"北京"}` {
		t.Errorf("分片合并后的参数不对: %s", calls[0].Args)
	}
	if finish != "tool_calls" {
		t.Errorf("finish = %q, want tool_calls", finish)
	}
}

// TestConsumeAgentV3Error 业务错误（流内 error 事件）应变成 UpstreamError 4011。
func TestConsumeAgentV3Error(t *testing.T) {
	const sse = `event: error
data: {"code":4011,"message":"We're sorry, your requests have exceeded the rate limit."}
`
	c := &Client{}
	err := c.consumeAgentV3(strings.NewReader(sse), nil, func(Delta) error { return nil })
	if err == nil {
		t.Fatal("应返回错误")
	}
	if !agentV3Fallback(err) {
		t.Errorf("4011 应可回退旧端点: %v", err)
	}
}
