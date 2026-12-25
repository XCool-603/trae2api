package traectl

// agentv3.go —— Trae agent-v3 通道：POST /api/agent/v3/create_agent_task
//
// 为什么需要它（2026-12 的实测事实，不是推测）：
//   - 2026-12-18 起 `llm_utils_chat`（chat_v3）对「网关/反向代理」这条链路开始
//     系统性返回业务码 4011（"requests have exceeded the rate limit"），
//     同一秒、同一账号在官方客户端里却完全正常；
//   - 新版官方客户端（ide_version 3.4.42）的主 agent 已经不走那条端点，
//     改走 `/api/agent/v3/create_agent_task`；
//   - 多个社区实现（dsh-xdpool#341、dsh-connect-trae#144、traework2api-panel#41、
//     trae2api-hub#35、magpie agentv3）在 12-22/12-23 都已切到这条通道。
//
// 这条通道与 llm_utils_chat 的差异（每一条都是踩出来的）：
//  1. 请求体是「masticate」加密：key = BASE_KEY 前 8 字节 XOR x-request-pin，
//     body = base64(nonce[12] || AES-256-GCM(key, aad=x-requested-at) || tag[16])；
//  2. 对话被压平成**一个** prompt 字符串（user_input.query 是 JSON 字符串）；
//  3. 工具不是 tools 数组，而是 mcp_tool_list + mcp_tool_name 白名单，
//     模型回的是 run_mcp，需要把 server_name/tool_name 还原回客户端的工具名；
//  4. SSE 事件名是 output / thought / tool_call / token_usage / turn_completion，
//     且流里没有 [DONE]；
//  5. 请求带 agent 自己的字段（agent_type/function/mode_type/agent_version/
//     permission_profile_id/...），少一个都可能被 4001 打回。

import (
	"bufio"
	"bytes"
	"context"
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
	"time"
)

const (
	// agentV3Path agent-v3 的创建任务端点。
	agentV3Path = "/api/agent/v3/create_agent_task"
	// agentV3DefaultOrigin 是 agent-v3 的默认主机。
	// 注意它和 chat 的 `trae-api-cn.mchost.guru` **不是同一台**。
	agentV3DefaultOrigin = "https://api5-normal.mchost.guru"
	// agentV3BaseKeyHex 是官方客户端内置的 masticate 基础密钥（32 字节 hex）。
	agentV3BaseKeyHex = "6195f24ca4d430f8a4833de7db8dac37d148a084e7464a351ffa68585c16b955"
	// agentV3DefaultVersion 是 agent-v3 的客户端版本（新版客户端 3.4.42 一系）。
	agentV3DefaultVersion = "3.4.42"
	// agentV3DefaultVersionCode 与上面的版本配套的构建号。
	agentV3DefaultVersionCode = "20261124"
	// agentV3PluginChannel 客户端写死的插件通道（CN 是 stable_cn）。
	agentV3PluginChannel = "stable_cn"
)

// agentV3AgentVersion 是 agent-v3 的协议版本标记。
const agentV3AgentVersion = "v3"

// agentV3Origin 返回 agent-v3 主机（配置覆盖优先）。
func (c *Client) agentV3Origin() string {
	if s := strings.TrimSpace(c.AgentV3Origin); s != "" {
		return strings.TrimRight(s, "/")
	}
	return agentV3DefaultOrigin
}

// agentV3BaseKey 返回 masticate 基础密钥的 hex。
func (c *Client) agentV3BaseKey() string {
	if s := strings.TrimSpace(c.AgentV3BaseKey); s != "" {
		return s
	}
	return agentV3BaseKeyHex
}

// agentV3Version 返回 agent-v3 的客户端版本号。
//
// 与旧 chat 通道的 appVersion 不同：agent-v3 的 ide_version 必须是与
// agent-v3 配套的新版客户端版本（3.4.x），拿旧的 3.5.x/3.3.x 会被判成异常客户端。
func (c *Client) agentV3Version() string {
	if v := strings.TrimSpace(c.IDEVersion); v != "" {
		return v
	}
	return agentV3DefaultVersion
}

// agentV3VersionCode 返回 agent-v3 的版本构建号。
func (c *Client) agentV3VersionCode() string {
	if v := strings.TrimSpace(c.IDEVersionCode); v != "" {
		return v
	}
	return agentV3DefaultVersionCode
}

// agentV3Key 由基础密钥与 8 字节 salt 派生出本次请求的 AES-256-GCM 密钥。
//
// 规则：key = BASE_KEY，前 8 字节与 salt 逐字节异或（其余 24 字节不变）。
func agentV3Key(baseHex string, salt []byte) ([]byte, error) {
	key, err := hex.DecodeString(strings.TrimSpace(baseHex))
	if err != nil {
		return nil, fmt.Errorf("traectl: agent-v3 基础密钥不是合法 hex: %w", err)
	}
	if len(key) != 32 {
		return nil, fmt.Errorf("traectl: agent-v3 基础密钥必须 32 字节（现 %d）", len(key))
	}
	if len(salt) != 8 {
		return nil, fmt.Errorf("traectl: agent-v3 salt 必须 8 字节（现 %d）", len(salt))
	}
	out := make([]byte, 32)
	copy(out, key)
	for i := 0; i < 8; i++ {
		out[i] ^= salt[i]
	}
	return out, nil
}

// agentV3Encrypt 按客户端的方式加密请求体。
//
// 返回 (base64 密文, x-request-pin 的 hex, x-requested-at 的秒级时间戳)。
// 密文布局：nonce[12] || ciphertext || tag[16]；AAD 是 ASCII 的 requested_at。
func agentV3Encrypt(plain []byte, baseHex string) (body, pinHex, ts string, err error) {
	salt := make([]byte, 8)
	if _, err = rand.Read(salt); err != nil {
		return "", "", "", fmt.Errorf("traectl: agent-v3 生成 salt: %w", err)
	}
	nonce := make([]byte, 12)
	if _, err = rand.Read(nonce); err != nil {
		return "", "", "", fmt.Errorf("traectl: agent-v3 生成 nonce: %w", err)
	}
	ts = strconv.FormatInt(time.Now().Unix(), 10)
	key, err := agentV3Key(baseHex, salt)
	if err != nil {
		return "", "", "", err
	}
	block, err := aes.NewCipher(key)
	if err != nil {
		return "", "", "", fmt.Errorf("traectl: agent-v3 初始化 AES: %w", err)
	}
	gcm, err := cipher.NewGCM(block)
	if err != nil {
		return "", "", "", fmt.Errorf("traectl: agent-v3 初始化 GCM: %w", err)
	}
	sealed := gcm.Seal(nil, nonce, plain, []byte(ts))
	blob := make([]byte, 0, len(nonce)+len(sealed))
	blob = append(blob, nonce...)
	blob = append(blob, sealed...)
	return base64.StdEncoding.EncodeToString(blob), hex.EncodeToString(salt), ts, nil
}

// ---------------------------------------------------------------------------
// 请求体
// ---------------------------------------------------------------------------

// flattenAgentV3 把规范化消息压平成 agent-v3 需要的单个 prompt 文本 + system 文本。
//
// 上游的 agent-v3 只有「一个 user_input」，没有 OpenAI 那种 messages 数组，
// 所以历史对话要自己拼成可读的 transcript（参考实现的做法）。
func flattenAgentV3(messages []ChatMessage) (prompt, system string) {
	return flattenAgentV3WithImages(messages, nil)
}

func flattenAgentV3WithImages(messages []ChatMessage, uploaded map[string]UploadedImage) (prompt, system string) {
	blocks := make([]string, 0, len(messages))
	systems := make([]string, 0, 2)
	for _, m := range messages {
		var sb strings.Builder
		for _, p := range m.Parts {
			if p.Type == "text" {
				sb.WriteString(p.Text)
				continue
			}
			if uploaded != nil {
				if _, ok := uploaded[strings.TrimSpace(p.ImageURL)]; ok {
					// 已上传并作为独立 image_url 片段放入 user_input.messages
					continue
				}
			}
			sb.WriteString("[图片（未上传，仅保留占位）]")
		}
		text := sb.String()
		role := strings.ToLower(strings.TrimSpace(m.Role))
		switch role {
		case "system", "developer":
			if strings.TrimSpace(text) != "" {
				systems = append(systems, text)
			}
		case "assistant":
			blocks = append(blocks, "Assistant: "+text)
		default:
			blocks = append(blocks, "User: "+text)
		}
	}
	return strings.Join(blocks, "\n\n"), strings.Join(systems, "\n\n")
}

// agentV3ToolServer 是注入给 agent-v3 的工具组。
type agentV3ToolServer struct {
	ServerName             string            `json:"server_name"`
	DeferLoadingServerName string            `json:"defer_loading_server_name"`
	Tools                  []agentV3ToolSpec `json:"tools"`
}

type agentV3ToolSpec struct {
	Name        string `json:"name"`
	FullLabel   string `json:"full_label"`
	Description string `json:"description"`
	InputSchema string `json:"input_schema"`
}

// agentV3ToolChoice 解析 OpenAI 的 tool_choice。
//
// 返回 (是否禁用工具, 指定工具名, 是否要求必须调用)。
func agentV3ToolChoice(v any) (disabled bool, only string, required bool) {
	switch t := v.(type) {
	case string:
		switch strings.ToLower(strings.TrimSpace(t)) {
		case "none":
			return true, "", false
		case "required", "any":
			return false, "", true
		}
	case map[string]any:
		fn, _ := t["function"].(map[string]any)
		if fn == nil {
			fn = t
		}
		if name, _ := fn["name"].(string); strings.TrimSpace(name) != "" {
			return false, strings.TrimSpace(name), false
		}
	}
	return false, "", false
}

// agentV3BuildTools 把 OpenAI 的 tools 转成 mcp_tool_list + mcp_tool_name。
//
// 上游只认 mcp_tool_list（按 server 分组）与 mcp_tool_name 白名单；
// input_schema 必须是 **JSON 字符串**（对象会被 4001 拒）。
// 返回的 names 是声明过的原始工具名，用于把 run_mcp 还原回客户端工具名。
func agentV3BuildTools(tools []Tool, choice any) (servers []agentV3ToolServer, names map[string][]string, declared []string) {
	disabled, only, _ := agentV3ToolChoice(choice)
	if disabled || len(tools) == 0 {
		return nil, map[string][]string{}, nil
	}
	specs := make([]agentV3ToolSpec, 0, len(tools))
	seen := map[string]bool{}
	for _, t := range tools {
		name := strings.TrimSpace(t.Name)
		if name == "" || seen[name] {
			continue
		}
		if only != "" && name != only {
			continue
		}
		schema := strings.TrimSpace(string(t.Parameters))
		if schema == "" || schema == "null" {
			schema = `{"type":"object","properties":{}}`
		}
		if schema[0] == '"' {
			var inner string
			if json.Unmarshal([]byte(schema), &inner) == nil && strings.TrimSpace(inner) != "" {
				schema = inner
			}
		}
		if !json.Valid([]byte(schema)) {
			schema = `{"type":"object","properties":{}}`
		}
		specs = append(specs, agentV3ToolSpec{
			Name:        name,
			FullLabel:   "client_" + name,
			Description: t.Description,
			InputSchema: schema,
		})
		seen[name] = true
		declared = append(declared, name)
	}
	if len(specs) == 0 {
		return nil, map[string][]string{}, nil
	}
	servers = []agentV3ToolServer{{
		ServerName:             "client",
		DeferLoadingServerName: "client",
		Tools:                  specs,
	}}
	names = map[string][]string{"client": append([]string(nil), declared...)}
	return servers, names, declared
}

// agentV3ConversationID 派生一个稳定的会话 ID。
//
// 为什么不用随机 UUID：上游按 conversation 做用量归组与前缀缓存；
// 每条消息都换 conversation 等于每次都在"新开会话"，缓存全灭。
// 这里用 (账号 + 首条 user 文本 [+ 显式 session]) 做 sha256，得到稳定的 UUID 形态。
func agentV3ConversationID(userID string, req ChatRequest) string {
	basis := "agent-v3|" + userID + "|"
	if sid := strings.TrimSpace(req.SessionID); sid != "" {
		basis += "session|" + sid
	} else {
		first := ""
		for _, m := range req.Messages {
			if strings.ToLower(m.Role) != "user" {
				continue
			}
			for _, p := range m.Parts {
				if p.Type == "text" && strings.TrimSpace(p.Text) != "" {
					first = strings.TrimSpace(p.Text)
					break
				}
			}
			if first != "" {
				break
			}
			break
		}
		basis += "first|" + first
	}
	sum := sha256.Sum256([]byte(basis))
	b := sum[:16]
	b[6] = (b[6] & 0x0f) | 0x40
	b[8] = (b[8] & 0x3f) | 0x80
	return fmt.Sprintf("%x-%x-%x-%x-%x", b[0:4], b[4:6], b[6:8], b[8:10], b[10:16])
}

// agentV3RenderVariables 渲染客户端的 render_context.variables。
//
// 这是 agent-v3 请求里的「模板变量」：官方客户端把日期、系统类型、sandbox 开关
// 等一大堆字段塞进去供 agent 模板渲染。少了它有些模型会根据空模板工作异常，
// 所以按参考实现完整给出（current_time 只精确到天，避免同一会话内变来变去把
// 上游的前缀缓存打掉）。
func agentV3RenderVariables(userID, deviceID, model, prompt, system string, now time.Time) map[string]any {
	weekday := now.Weekday().String()
	cur := now.Format("20060102") + " 00:00:00, " + weekday
	uid := deviceID
	if uid == "" {
		uid = userID
	}
	var customSystem any
	if strings.TrimSpace(system) != "" {
		customSystem = system
	}
	return map[string]any{
		"agent_name":                      "Agent",
		"agent_type":                      "solo_agent",
		"is_solo_mode":                    true,
		"is_in_chat_mode":                 false,
		"is_in_plan_v2":                   true,
		"finish_tool_name":                "finish",
		"response_can_be_text":            true,
		"native_function_call":            true,
		"is_auto_mode":                    false,
		"powered_by":                      model,
		"date":                            now.Format("2006-01-02"),
		"current_time":                    cur,
		"user_timezone":                   "Asia/Shanghai",
		"workspace_folder":                "",
		"workspace_folders":               "",
		"workspace_rule":                  "",
		"global_rule":                     "",
		"left_turns":                      nil,
		"enable_multi_agent_reader":       false,
		"sub_agents":                      nil,
		"parent_agent_instruction":        nil,
		"user_auto_run_prompt":            nil,
		"custom_agent_prompt":             customSystem,
		"system_type":                     "Windows",
		"locale":                          "zh-cn",
		"language_settings":               "zh-cn",
		"environment_context":             "",
		"os_version":                      "Windows 11 Pro",
		"available_commands":              nil,
		"actived_environments":            "",
		"supported_environments":          "",
		"init_env_enabled":                "true",
		"has_terminal_info":               true,
		"max_terminals_count":             5,
		"available_terminals_count":       0,
		"available_terminals":             "<available_terminal>\nNo available terminals. Running command will automatically create a new terminal.\n</available_terminal>",
		"terminal_shell_type":             "powershell7+",
		"memory_info":                     nil,
		"project_chat_memory_folder":      "",
		"chat_memory_folder":              "",
		"project_id_for_chat_memory":      "",
		"enable_chat_memory_with_history": false,
		"enable_todo_list":                true,
		"empty_todo_list":                 true,
		"current_filename":                "",
		"brand":                           "Trae",
		"hash_workspace":                  false,
		"hash_code":                       0,
		"hash_file":                       0,
		"hash_folder":                     0,
		"is_command":                      false,
		"identifier":                      "",
		"is_inline_chat":                  false,
		"badge_clickable":                 true,
		"workspace_path":                  "",
		"file_path":                       nil,
		"is_workspace_folder_changed":     false,
		"is_worktree":                     false,
		"home_dir":                        "",
		"unique_user_id":                  uid,
		"workspace_id":                    "",
		"user_data_dir":                   "",
		"skills_dir":                      nil,
		"vm_session_base_dir":             nil,
		"work_dir":                        nil,
		"upload_dir":                      nil,
		"design_libraries_dir":            nil,
		"enable_terminal_tool":            nil,
		"enable_plan_mode":                nil,
		"language":                        "",
		"raw_input":                       prompt,
		"input":                           prompt,
		"doc_type":                        "",
		"sandbox_mode_enabled":            "true",
		"sandbox_filesystem_config":       "",
		"sandbox_network_config":          nil,
		"ralph_loop_context":              nil,
		"is_scheduled_task":               nil,
	}
}

// agentV3RequestSeq 是一次会话内的请求序号（本次网关是无状态转发，恒为 1）。
const agentV3RequestSeq = 1

// buildAgentV3Body 组装 create_agent_task 的请求体（无上传图片时的兼容入口）。
func (c *Client) buildAgentV3Body(req ChatRequest, cred Credentials, machineID, deviceID string) (map[string]any, []string, error) {
	return c.buildAgentV3BodyWithImages(req, cred, machineID, deviceID, nil)
}

// buildAgentV3BodyWithImages 组装 create_agent_task 的请求体，并将已上传的图片写入 query 与 user_input.messages。
func (c *Client) buildAgentV3BodyWithImages(req ChatRequest, cred Credentials, machineID, deviceID string, uploaded map[string]UploadedImage) (map[string]any, []string, error) {
	prompt, system := flattenAgentV3WithImages(req.Messages, uploaded)
	var orderedImgs []UploadedImage
	seenImg := map[string]bool{}
	for _, m := range req.Messages {
		for _, p := range m.Parts {
			if p.Type != "image_url" {
				continue
			}
			k := strings.TrimSpace(p.ImageURL)
			if img, ok := uploaded[k]; ok && !seenImg[img.URI] {
				seenImg[img.URI] = true
				orderedImgs = append(orderedImgs, img)
			}
		}
	}
	if strings.TrimSpace(prompt) == "" && len(orderedImgs) == 0 {
		return nil, nil, fmt.Errorf("traectl: agent-v3 请求缺少可发送的对话内容")
	}
	servers, names, declared := agentV3BuildTools(req.Tools, req.ToolChoice)
	numericDev := resolveChatDeviceID(deviceID, machineID, cred.UserID)

	queryItems := make([]any, 0, 1+len(orderedImgs))
	if strings.TrimSpace(prompt) != "" {
		queryItems = append(queryItems, map[string]any{"type": "text", "data": map[string]any{"content": prompt}})
	}
	for _, img := range orderedImgs {
		queryItems = append(queryItems, map[string]any{
			"type": "image",
			"data": map[string]any{
				"uri":       img.URI,
				"url":       img.BestURL(),
				"image_id":  img.ResourceIDOrURI(),
				"mime_type": img.MimeType,
			},
		})
	}
	query, err := json.Marshal(queryItems)
	if err != nil {
		return nil, nil, err
	}
	userMessages := make([]any, 0, 1+len(orderedImgs))
	if strings.TrimSpace(prompt) != "" {
		userMessages = append(userMessages, map[string]any{"type": "text", "text_content": prompt})
	}
	for _, img := range orderedImgs {
		userMessages = append(userMessages, map[string]any{
			"type":      "image_url",
			"image_id":  img.ResourceIDOrURI(),
			"image_url": map[string]any{"url": img.BestURL()},
		})
	}
	vars := agentV3RenderVariables(cred.UserID, numericDev, req.Model, prompt, system, time.Now())
	varsJSON, err := json.Marshal(vars)
	if err != nil {
		return nil, nil, err
	}
	rawRules := []any{}
	if strings.TrimSpace(system) != "" {
		rawRules = append(rawRules, map[string]any{
			"file_path": "SYSTEM_INSTRUCTIONS.md",
			"content":   system,
			"rule_type": "always_apply",
		})
	}

	convID := agentV3ConversationID(cred.UserID, req)
	sessionID := newShortHex(24)
	uid := cred.UserID
	body := map[string]any{
		"agent_id":              nil,
		"tunnel_id":             nil,
		"is_custom_model":       false,
		"provider":              "",
		"conversation_id":       convID,
		"session_id":            sessionID,
		"user_id":               uid,
		"device_id":             numericDev,
		"ide_version":           c.agentV3Version(),
		"plugin_channel":        agentV3PluginChannel,
		"agent_type":            "solo_agent",
		"function":              "solo_agent",
		"config_name":           req.Model,
		"model_name":            req.Model,
		"config_source":         1,
		"agent_version":         agentV3AgentVersion,
		"mode_type":             2,
		"is_solo_mode":          true,
		"session_type":          "side_chat",
		"permission_profile_id": "auto_approval",
		"extra":                 map[string]any{"auth_token": cred.Token, "user_scope": "marscode"},
		"query":                 string(query),
		"user_input": map[string]any{
			"id":       newShortHex(24),
			"messages": userMessages,
			"query":    string(query),
		},
		"history_id_list":                    []any{},
		"missing_history":                    nil,
		"available_tool_list":                []any{},
		"mcp_tool_list":                      servers,
		"mcp_tool_name":                      names,
		"render_context":                     map[string]any{"variables": string(varsJSON), "references": map[string]any{}},
		"request_seq":                        agentV3RequestSeq,
		"queue_id":                           nil,
		"custom_agent_list":                  []any{},
		"custom_subagent_info":               map[string]any{},
		"skill_list":                         []any{},
		"skill_list_changed":                 false,
		"access_type":                        0,
		"is_remote_req":                      false,
		"mcp_folder_base_path":               "",
		"enable_decouple_model_extra_config": true,
		"history_message_limit":              600,
		"raw_rules":                          rawRules,
		"extra_config": map[string]any{
			"disable_parallel_agent":                    true,
			"enable_todo_list":                          true,
			"enable_core_memory":                        false,
			"enable_ask_user_question_tool_user_config": true,
			"enable_init_command_user_config":           false,
			"enable_chat_memory_user_config":            false,
			"enable_cloud_memory_client_config":         false,
			"disable_exit_plan_mode_tool":               true,
			"visible_session_ids":                       nil,
			"hooks_configured":                          false,
		},
	}
	if declared == nil {
		declared = []string{}
	}
	return body, declared, nil
}

// agentV3Headers 构造 agent-v3 的请求头。
//
// 与 llm_utils_chat 的差别：多了 X-Request-Pin / X-Requested-At（加密用）、
// X-Harness / X-Bridge-Transport / X-Agent-Host-Type 等 harness 标记，
// 以及新版的 UA（TraeClient/TTNet）。
func (c *Client) agentV3Headers(cred Credentials, machineID, deviceID, pin, ts string) map[string]string {
	ver := c.agentV3Version()
	code := c.agentV3VersionCode()
	numericDev := resolveChatDeviceID(deviceID, machineID, cred.UserID)
	nowMS := strconv.FormatInt(time.Now().UnixMilli(), 10)
	trace := newHex(32)
	span := trace[:16]
	reqID := "req_" + newUUID()
	return map[string]string{
		"Content-Type":         "application/json",
		"Accept":               "text/event-stream",
		"User-Agent":           "TraeClient/TTNet",
		"Authorization":        "Cloud-IDE-JWT " + cred.Token,
		"X-Cloudide-Token":     cred.Token,
		"X-Ide-Token":          cred.Token,
		"X-Uid":                cred.UserID,
		"X-App-Id":             chatAppID,
		"App-Version":          ver,
		"X-App-Version":        ver,
		"X-Ide-Version":        ver,
		"X-Ide-Version-Code":   code,
		"X-App-Version-Code":   code,
		"X-Ide-Version-Type":   "stable",
		"X-Plugin-Channel":     agentV3PluginChannel,
		"Package-Type":         agentV3PluginChannel,
		"X-Device-Id":          numericDev,
		"X-Machine-Id":         machineID,
		"X-Device-Type":        "windows",
		"X-Device-Cpu":         "Intel",
		"X-OS-Version":         "Windows 11 Pro",
		"X-Device-Brand":       "All Series",
		"Request-Traffic-Type": "prod",
		"X-User-Region":        "CN",
		"X-Harness":            "1",
		"X-Bridge-Transport":   "aha",
		"X-Agent-Host-Type":    "0",
		"X-Lgw-Req-Sdk-Type":   "3",
		"X-Custom-Trace-Id":    trace,
		"Traceparent":          "00-" + trace + "-" + span + "-01",
		"X-Flow-Traceparent":   "04-" + trace + "-" + span + "-01",
		"X-Request-Id":         reqID,
		"X-Trae-Request-Id":    newUUID(),
		"X-Request-Pin":        pin,
		"X-Requested-At":       ts,
		"X-Requested-At-Ms":    nowMS,
	}
}

// newHex 返回 n 字节随机数据的 hex（n=16 → 32 个 hex 字符）。
func newHex(n int) string {
	b := make([]byte, n)
	if _, err := rand.Read(b); err != nil {
		return strings.Repeat("0", n*2)
	}
	return hex.EncodeToString(b)
}

// newShortHex 返回 n 个 hex 字符的随机串（n 为偶数）。
func newShortHex(n int) string {
	s := newHex((n + 1) / 2)
	if len(s) > n {
		return s[:n]
	}
	return s
}

// ---------------------------------------------------------------------------
// SSE
// ---------------------------------------------------------------------------

type agentV3Event struct {
	Code           *int            `json:"code"`
	Message        string          `json:"message"`
	Msg            string          `json:"msg"`
	Response       string          `json:"response"`
	Content        string          `json:"content"`
	Reasoning      string          `json:"reasoning_content"`
	Thought        string          `json:"thought"`
	ToolCallID     string          `json:"toolcall_id"`
	ToolCallIDAlt  string          `json:"tool_call_id"`
	ToolName       string          `json:"tool_name"`
	Name           string          `json:"name"`
	AgentRunID     string          `json:"agent_run_id"`
	Arguments      json.RawMessage `json:"arguments"`
	Args           json.RawMessage `json:"args"`
	TaskCompletion *bool           `json:"task_completion"`
	FinishReason   string          `json:"finish_reason"`
	StopReason     string          `json:"stop_reason"`
	Usage          json.RawMessage `json:"usage"`
	Error          json.RawMessage `json:"error"`
}

// agentV3ToolAcc 聚合一次工具调用的分片。
type agentV3ToolAcc struct {
	id      string
	name    string
	runID   string
	raw     []json.RawMessage
	rawSeen []string
}

// agentV3Unwrap 把 run_mcp 的 {server_name, tool_name, args} 还原回客户端工具名与参数。
func agentV3Unwrap(name string, args map[string]any, declared map[string]bool) (string, map[string]any) {
	n := strings.TrimSpace(name)
	if n != "run_mcp" {
		return n, args
	}
	inner := ""
	if v, ok := args["tool_name"].(string); ok {
		inner = v
	} else if v, ok := args["name"].(string); ok {
		inner = v
	}
	inner = strings.TrimSpace(inner)
	if inner == "" {
		return n, args
	}
	// run_mcp 里给的是 full_label（client_xxx）时剥回原始名；只在声明过时剥。
	if len(declared) > 0 && !declared[inner] {
		if strings.HasPrefix(inner, "client_") && declared[inner[len("client_"):]] {
			inner = inner[len("client_"):]
		}
	}
	if a, ok := args["args"]; ok {
		return inner, asMap(a)
	}
	if a, ok := args["arguments"]; ok {
		return inner, asMap(a)
	}
	return inner, map[string]any{}
}

func asMap(v any) map[string]any {
	switch t := v.(type) {
	case map[string]any:
		return t
	case string:
		var m map[string]any
		if json.Unmarshal([]byte(t), &m) == nil && m != nil {
			return m
		}
	}
	return map[string]any{}
}

// mergeAgentV3Args 合并流式传来的 arguments 分片。
//
// 上游的 arguments 是**被切成多段的 JSON 字符串**（每段都不完整，例如
// `{"city":"北` 与 `京"}`）：必须先把字符串拼起来再解析。也兼容
// 「整段快照」式（每段本身就是完整 JSON 对象）。
func mergeAgentV3Args(fragments []json.RawMessage) map[string]any {
	var buf strings.Builder
	var acc map[string]any
	for _, frag := range fragments {
		if len(frag) == 0 {
			continue
		}
		var s string
		if json.Unmarshal(frag, &s) == nil {
			if m, ok := tryJSONObject(s); ok {
				acc = m
				buf.Reset()
				continue
			}
			buf.WriteString(s)
			if m, ok := tryJSONObject(buf.String()); ok {
				acc = m
				buf.Reset()
			}
			continue
		}
		// arguments 直接就是对象（未字符串化）
		if m, ok := tryJSONObject(string(frag)); ok {
			acc = m
		}
	}
	if acc == nil {
		acc = map[string]any{}
	}
	return acc
}

// tryJSONObject 尝试把一个字符串解析成 JSON 对象。
func tryJSONObject(s string) (map[string]any, bool) {
	var v any
	if err := json.Unmarshal([]byte(s), &v); err != nil {
		return nil, false
	}
	m, ok := v.(map[string]any)
	return m, ok
}

// consumeAgentV3 解析 agent-v3 的 SSE 流并回调增量。
func (c *Client) consumeAgentV3(r io.Reader, declared []string, onDelta func(Delta) error) error {
	sc := bufio.NewScanner(r)
	sc.Buffer(make([]byte, 0, 64<<10), 8<<20)

	declaredSet := map[string]bool{}
	for _, n := range declared {
		declaredSet[n] = true
	}

	emit := func(d Delta) error {
		if onDelta == nil {
			return nil
		}
		return onDelta(d)
	}

	var (
		event         string
		dataBuf       []string
		hasText       bool
		sawTurnDone   bool
		finish        string
		usage         *Usage
		errCode       int
		errMsg        string
		hasErr        bool
		tools         = map[string]*agentV3ToolAcc{}
		toolOrder     []string
		lastKeepalive time.Time
	)

	flush := func() (stop bool) {
		if len(dataBuf) == 0 && event == "" {
			return false
		}
		ev := event
		raw := strings.TrimSpace(strings.Join(dataBuf, "\n"))
		event = ""
		dataBuf = nil
		if raw == "" {
			return false
		}
		var me agentV3Event
		if err := json.Unmarshal([]byte(raw), &me); err != nil {
			return false
		}
		switch ev {
		case "error":
			hasErr = true
			if me.Code != nil {
				errCode = *me.Code
			}
			errMsg = firstNonEmptyStr(me.Message, me.Msg)
			return true
		case "thought":
			if me.Reasoning != "" {
				_ = emit(Delta{Reasoning: me.Reasoning})
			}
			if me.Thought != "" {
				hasText = true
				_ = emit(Delta{Content: me.Thought})
			}
		case "output", "message":
			if me.Reasoning != "" {
				_ = emit(Delta{Reasoning: me.Reasoning})
			}
			text := firstNonEmptyStr(me.Response, me.Content)
			if text != "" {
				hasText = true
				_ = emit(Delta{Content: text})
			}
		case "tool_call":
			tcid := firstNonEmptyStr(me.ToolCallID, me.ToolCallIDAlt)
			name := firstNonEmptyStr(me.ToolName, me.Name)
			if tcid == "" && name == "" {
				return false
			}
			key := tcid
			if key == "" {
				key = "name:" + name
			}
			slot := tools[key]
			if slot == nil {
				id := tcid
				if id == "" {
					id = "call_" + newShortHex(24)
				}
				slot = &agentV3ToolAcc{id: id}
				tools[key] = slot
				toolOrder = append(toolOrder, key)
			}
			if name != "" {
				slot.name = name
			}
			if me.AgentRunID != "" {
				slot.runID = me.AgentRunID
			}
			if len(me.Arguments) > 0 && string(me.Arguments) != "\"\"" {
				slot.raw = append(slot.raw, me.Arguments)
			} else if len(me.Args) > 0 && string(me.Args) != "null" {
				slot.raw = append(slot.raw, me.Args)
			}
		case "token_usage":
			u := parseAgentV3UsageRaw(raw)
			if u != nil {
				if usage == nil {
					usage = u
				} else {
					mergeUsage(usage, u)
				}
			}
		case "turn_completion", "done", "chat_done":
			sawTurnDone = true
			if r := strings.ToLower(strings.TrimSpace(firstNonEmptyStr(me.FinishReason, me.StopReason))); r != "" {
				finish = mapAgentV3Finish(r)
			}
		default:
			// task_created / model_config / agent_status / context_usage / ...
			// 都是簿记帧：不进正文，但转成心跳（限流 2s 一次），让上层尽早开流。
			if now := time.Now(); now.Sub(lastKeepalive) >= 2*time.Second {
				lastKeepalive = now
				_ = emit(Delta{Keepalive: true})
			}
		}
		return false
	}

	for sc.Scan() {
		line := strings.TrimRight(sc.Text(), "\r")
		if line == "" {
			if flush() {
				break
			}
			continue
		}
		if strings.HasPrefix(line, ":") {
			continue
		}
		switch {
		case strings.HasPrefix(line, "event:"):
			event = strings.TrimSpace(line[len("event:"):])
		case strings.HasPrefix(line, "data:"):
			dataBuf = append(dataBuf, strings.TrimSpace(line[len("data:"):]))
		}
	}
	if !sawTurnDone && !hasErr {
		flush()
	}
	if err := sc.Err(); err != nil {
		return &consumedError{fmt.Errorf("traectl: 读取 agent-v3 SSE: %w", err)}
	}

	if hasErr {
		code := errCode
		msg := errMsg
		up := &UpstreamError{
			Status: 200,
			Body:   fmt.Sprintf(`{"code":%d,"message":%q}`, code, msg),
			Path:   "agent-v3:sse:error",
		}
		return &consumedError{up}
	}

	// 工具调用：把分片合并 → 还原 run_mcp → 一次性发出。
	if len(toolOrder) > 0 {
		calls := make([]ToolCallDelta, 0, len(toolOrder))
		for i, key := range toolOrder {
			slot := tools[key]
			args := mergeAgentV3Args(slot.raw)
			name, realArgs := agentV3Unwrap(slot.name, args, declaredSet)
			if name == "" {
				continue
			}
			rawArgs, _ := json.Marshal(realArgs)
			calls = append(calls, ToolCallDelta{Index: i, ID: slot.id, Name: name, Args: string(rawArgs)})
		}
		if len(calls) > 0 {
			if err := emit(Delta{ToolCalls: calls}); err != nil {
				return &consumedError{err}
			}
			if finish == "" || finish == "stop" {
				finish = "tool_calls"
			}
			return emit(Delta{FinishReason: finish, Usage: usage})
		}
	}

	if finish == "" {
		finish = "stop"
	}
	if !hasText && finish == "stop" {
		// 上游流提前结束且没有任何内容：明确报错，别让上层以为成功。
		up := &UpstreamError{
			Status: 200,
			Body:   `{"code":4023,"message":"agent-v3 流结束但没有返回任何内容"}`,
			Path:   "agent-v3:empty",
		}
		return &consumedError{up}
	}
	return emit(Delta{FinishReason: finish, Usage: usage})
}

func mapAgentV3Finish(r string) string {
	switch r {
	case "end_turn", "stop":
		return "stop"
	case "tool_use", "tool_calls":
		return "tool_calls"
	case "max_tokens", "length":
		return "length"
	default:
		return r
	}
}

// parseAgentV3UsageRaw 把 token_usage 帧解析成 Usage（兼容 usage 嵌套与若干别名）。
func parseAgentV3UsageRaw(raw string) *Usage {
	var m map[string]any
	if err := json.Unmarshal([]byte(raw), &m); err != nil {
		return nil
	}
	if inner, ok := m["usage"].(map[string]any); ok {
		m = inner
	}
	get := func(keys ...string) int {
		for _, k := range keys {
			if v, ok := m[k]; ok {
				switch t := v.(type) {
				case float64:
					return int(t)
				case string:
					if n, err := strconv.Atoi(t); err == nil {
						return n
					}
				}
			}
		}
		return 0
	}
	u := &Usage{
		PromptTokens:             get("prompt_tokens", "input_tokens"),
		CompletionTokens:         get("completion_tokens", "output_tokens"),
		TotalTokens:              get("total_tokens"),
		CacheReadInputTokens:     get("cache_read_input_tokens", "cached_tokens", "prompt_cache_hit_tokens"),
		CacheCreationInputTokens: get("cache_creation_input_tokens"),
		ReasoningTokens:          get("reasoning_tokens"),
	}
	if u.TotalTokens == 0 {
		u.TotalTokens = u.PromptTokens + u.CompletionTokens
	}
	if u.PromptTokens == 0 && u.CompletionTokens == 0 {
		return nil
	}
	return u
}

func mergeUsage(dst, src *Usage) {
	if src.PromptTokens > 0 {
		dst.PromptTokens = src.PromptTokens
	}
	if src.CompletionTokens > 0 {
		dst.CompletionTokens = src.CompletionTokens
	}
	if src.TotalTokens > 0 {
		dst.TotalTokens = src.TotalTokens
	}
	if src.CacheReadInputTokens > 0 {
		dst.CacheReadInputTokens = src.CacheReadInputTokens
	}
	if src.CacheCreationInputTokens > 0 {
		dst.CacheCreationInputTokens = src.CacheCreationInputTokens
	}
	if src.ReasoningTokens > 0 {
		dst.ReasoningTokens = src.ReasoningTokens
	}
}

// agentV3Fallback 判断 agent-v3 失败后是否值得回退到旧 llm_utils_chat 端点。
//
// 只在「这条通道不可用」时回退：业务码 4011（限流/已停用）、404/405、5xx。
// 账号级凭据错误（401/403/2xxxx）不回退 —— 换端点也一样。
func agentV3Fallback(err error) bool {
	var ue *UpstreamError
	if !errors.As(err, &ue) {
		return false
	}
	if ue.Status == http.StatusNotFound || ue.Status == http.StatusMethodNotAllowed || ue.Status >= 500 {
		return true
	}
	if code := ue.UpstreamCode(); code == 4011 {
		return true
	}
	return false
}

// chatAgentV3 走 agent-v3 通道完成一次对话。
func (c *Client) chatAgentV3(ctx context.Context, req ChatRequest, onDelta func(Delta) error) error {
	uploaded, err := c.uploadRequestImages(ctx, req)
	if err != nil {
		return err
	}
	cred, machineID, deviceID := c.Store.Snapshot()
	body, declared, err := c.buildAgentV3BodyWithImages(req, cred, machineID, deviceID, uploaded)
	if err != nil {
		return err
	}
	plain, err := json.Marshal(body)
	if err != nil {
		return fmt.Errorf("traectl: 序列化 agent-v3 请求: %w", err)
	}
	encoded, pin, ts, err := agentV3Encrypt(plain, c.agentV3BaseKey())
	if err != nil {
		return err
	}

	reqCtx, cancelReq := context.WithCancel(ctx)
	defer cancelReq()

	do := func() (*http.Response, error) {
		httpReq, err := http.NewRequestWithContext(reqCtx, http.MethodPost,
			c.agentV3Origin()+agentV3Path, bytes.NewReader([]byte(encoded)))
		if err != nil {
			return nil, fmt.Errorf("traectl: 构造 agent-v3 请求: %w", err)
		}
		cred, machineID, deviceID := c.Store.Snapshot()
		for k, v := range c.agentV3Headers(cred, machineID, deviceID, pin, ts) {
			httpReq.Header.Set(k, v)
		}
		return c.client().Do(httpReq)
	}

	resp, err := do()
	if err != nil {
		closeIdleOnFailure(c.transport())
		return &TransportError{Op: "agent-v3", Err: err}
	}
	if resp.StatusCode == http.StatusUnauthorized {
		io.Copy(io.Discard, io.LimitReader(resp.Body, 1<<16))
		resp.Body.Close()
		if rerr := c.Store.Refresh(ctx); rerr != nil {
			return fmt.Errorf("traectl: agent-v3 401 后续期失败: %w", rerr)
		}
		if c.OnRefresh != nil {
			if cred2, _, _ := c.Store.Snapshot(); true {
				c.OnRefresh(c.Store.Product.Key, cred2.ExpiredAt)
			}
		}
		resp, err = do()
		if err != nil {
			closeIdleOnFailure(c.transport())
			return &TransportError{Op: "agent-v3(重试)", Err: err}
		}
	}

	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		defer resp.Body.Close()
		raw, _ := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
		return &UpstreamError{Status: resp.StatusCode, Body: string(raw), Path: agentV3Path}
	}

	// 上游有时会以 200 + application/json 返回错误体（而不是 SSE）。
	if ct := strings.ToLower(resp.Header.Get("Content-Type")); strings.Contains(ct, "application/json") {
		defer resp.Body.Close()
		raw, _ := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
		return &UpstreamError{Status: 200, Body: string(raw), Path: agentV3Path}
	}

	var respBody io.ReadCloser = resp.Body
	if c.IdleTimeout > 0 {
		respBody = monitorBody(resp.Body, c.IdleTimeout, cancelReq)
	}
	defer respBody.Close()
	return c.consumeAgentV3(respBody, declared, onDelta)
}
