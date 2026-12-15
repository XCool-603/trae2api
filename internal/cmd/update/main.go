// Command update 检查并执行 Trae2Api 自更新。
//
// 用法：
//
//	trae2api update                # 检查最新版本（默认走本地网关，网关离线时直连发布源）
//	trae2api update -apply         # 一键下载校验并热更新重启
//	trae2api update -auto=true     # 开启后台自动静默升级
package update

import (
	"context"
	"flag"
	"fmt"
	"os"
	"strings"
	"time"

	"trae2api/internal/cli"
	"trae2api/internal/server"
)

// Run 执行 update 子命令，返回退出码。
func Run(args []string) int {
	return cli.RunArgs(func() error { return run(args) })
}

func run(args []string) error {
	fs := flag.NewFlagSet("update", flag.ContinueOnError)
	base, key := cli.GatewayFlags(fs)
	apply := fs.Bool("apply", false, "发现新版本后立即下载校验并热更新重启")
	autoFlag := fs.String("auto", "", "开启/关闭后台自动更新（true / false）")
	asJSON := fs.Bool("json", false, "以 JSON 格式输出")

	fs.Usage = func() {
		fmt.Fprint(os.Stderr, `update —— 检查与一键自动更新

用法:
  trae2api update [flags]            检查当前版本与最新发布版
  trae2api update -apply [flags]     立即下载、校验 SHA256 并热更新重启
  trae2api update -auto=true         开启/关闭后台自动静默升级

选项:
  -apply         立即应用更新并重启网关
  -auto string   设置后台自动升级开关 (true / false)
  -json          以 JSON 输出
  -url string    网关地址 (默认 TRAE2API_URL 或 http://127.0.0.1:7870)
  -key string    网关 API Key (默认 TRAE2API_KEY)
`)
	}

	if err := fs.Parse(args); err != nil {
		return cli.Usagef("%v", err)
	}

	c := cli.NewClient(*base, *key)

	if v := strings.TrimSpace(*autoFlag); v != "" {
		var enable bool
		switch strings.ToLower(v) {
		case "true", "1", "on", "yes":
			enable = true
		case "false", "0", "off", "no":
			enable = false
		default:
			return cli.Usagef("无效的 -auto 参数 %q，请填 true 或 false", v)
		}
		var out map[string]any
		if err := c.Post("/admin/system/update/config", map[string]bool{"auto_apply": enable}, &out); err != nil {
			return err
		}
		if *asJSON {
			cli.JSON(out)
			return nil
		}
		fmt.Println(out["message"])
		return nil
	}

	if *apply {
		var out map[string]any
		if err := c.Post("/admin/system/update/apply", map[string]any{}, &out); err != nil {
			return err
		}
		if *asJSON {
			cli.JSON(out)
			return nil
		}
		fmt.Println(out["message"])
		return nil
	}

	var check server.UpdateCheckResponse
	if err := c.Get("/admin/system/update/check", &check); err != nil {
		// 网关离线时降级为直连检查
		ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancel()
		direct, derr := server.CheckUpdate(ctx, "XCool-603/trae2api", server.Version)
		if derr != nil {
			return err
		}
		check = *direct
	}

	if *asJSON {
		cli.JSON(check)
		return nil
	}

	fmt.Printf("当前版本: %s\n", check.Current)
	if check.Latest != "" {
		fmt.Printf("最新版本: %s\n", check.Latest)
	}
	fmt.Printf("运行环境: %s\n", map[bool]string{true: "Docker 容器", false: "宿主机二进制"}[check.IsDocker])
	fmt.Printf("热更支持: %s\n", map[bool]string{true: "支持（一键校验替换并重启）", false: "需通过镜像更新"}[check.Supported])
	fmt.Printf("后台自动: %s\n", map[bool]string{true: "已开启", false: "未开启"}[check.AutoApply])
	if check.HasUpdate {
		fmt.Println("更新状态: 发现新版本! 可运行 `trae2api update -apply` 一键升级")
	} else {
		fmt.Println("更新状态: 已是最新版本")
	}
	if check.Reason != "" {
		fmt.Printf("说明:     %s\n", check.Reason)
	}
	return nil
}
