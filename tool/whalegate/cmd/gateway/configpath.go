package main

import (
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
)

// findConfig locates the config file a launch should use.
//
// A bare double-click sets the working directory to the exe's folder, but a
// shortcut, a service or an installer-run start does not, so "config.yaml" in
// the working directory alone made the first run fail with a path the user
// never chose. The search order is therefore:
//
//  1. the working directory (a terminal launch keeps its explicit default),
//  2. the executable's own folder (the unpack-and-run case),
//  3. <AppData>\whalegate\config.yaml (the installed case).
//
// The first existing file wins; when none exists, the last candidate is the
// place a starter template is written so the next launch finds it.
func findConfig(explicit string) (path string, found bool) {
	if explicit != "" && explicit != "config.yaml" {
		if _, err := os.Stat(explicit); err == nil {
			return explicit, true
		}
		return explicit, false
	}
	for _, dir := range configDirs() {
		p := filepath.Join(dir, "config.yaml")
		if _, err := os.Stat(p); err == nil {
			return p, true
		}
	}
	return filepath.Join(configDirs()[len(configDirs())-1], "config.yaml"), false
}

// configDirs lists where config.yaml is searched, most permanent last.
func configDirs() []string {
	dirs := []string{"."}
	if exe, err := os.Executable(); err == nil {
		if resolved, rerr := filepath.EvalSymlinks(exe); rerr == nil {
			exe = resolved
		}
		dirs = append(dirs, filepath.Dir(exe))
	}
	dirs = append(dirs, userConfigDir())
	return dedupeDirs(dirs)
}

func dedupeDirs(dirs []string) []string {
	seen := map[string]bool{}
	out := dirs[:0]
	for _, d := range dirs {
		abs, err := filepath.Abs(d)
		if err != nil {
			abs = d
		}
		if seen[abs] {
			continue
		}
		seen[abs] = true
		out = append(out, abs)
	}
	return out
}

// userConfigDir is the per-user directory for the config an installed copy
// keeps: <AppData>\whalegate.
func userConfigDir() string {
	if base, err := os.UserConfigDir(); err == nil && base != "" {
		return filepath.Join(base, "whalegate")
	}
	return "."
}

// firstRunTemplate is a config that starts cleanly and tells the user exactly
// what to fill in. It is a real platform entry, not a placeholder, so the
// console opens with a platform visible and one obvious key field instead of an
// error page.
const firstRunTemplate = `# whalegate — 第一次启动自动生成的配置
#
# 只需改这里：
#   1. 给下面这个平台填上真实的上游 key（或改成环境变量 ${OPENAI_API_KEY}）
#   2. base_url 换成你实际用的兼容接口
# 保存后关掉网关再双击打开，控制台里就能看到平台「可用」。
#
# 更多平台、账号池、auto 聚合路由、模型别名，见仓库里的 config.example.yaml。

listen: 127.0.0.1:8787

platforms:
  - name: openai
    type: openai_responses
    base_url: https://api.openai.com/v1
    # 客户端的本地 key（不是上游 key），只用来保护本机网关。
    keys:
      - sk-local-openai-please-change
    accounts:
      - label: main
        # 把 dummy 换成你的上游 key；也可以用 ${OPENAI_API_KEY}
        api_key: dummy
    models:
      - gpt-5.1-codex
`

// ensureConfig writes the starter template when no config file exists. It
// reports the path so the caller can tell the user where it went.
func ensureConfig(path string) (string, error) {
	if _, err := os.Stat(path); err == nil {
		return path, nil
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return "", fmt.Errorf("创建配置目录失败：%w", err)
	}
	if err := os.WriteFile(path, []byte(firstRunTemplate), 0o600); err != nil {
		return "", fmt.Errorf("写入配置模板失败：%w", err)
	}
	return path, nil
}

// configMissing reports whether err is the "file does not exist" case, which
// deserves a first-run explanation rather than a stack of OS text.
func configMissing(err error) bool {
	return errors.Is(err, fs.ErrNotExist)
}

// explainConfigFailure turns a config error into an actionable message plus the
// list of places that were searched.
func explainConfigFailure(path string, err error, log *slog.Logger) (string, string) {
	if configMissing(err) {
		places := ""
		for _, d := range configDirs() {
			places += "<li><code>" + d + "</code></li>"
		}
		return "找不到配置文件 config.yaml / config file not found",
			"程序会依次在这些目录里找 config.yaml，都没找到：<ul>" + places + "</ul>" +
				"已经尝试在 <code>" + path + "</code> 生成一份可直接编辑的模板；" +
				"也可以把 config.yaml 放到 whalegate.exe 旁边再启动，或用 <code>-config D:\\路径\\config.yaml</code> 指定。"
	}
	return "配置加载失败 / config load failed", ""
}
