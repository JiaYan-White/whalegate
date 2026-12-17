package gateway

import (
	"encoding/json"
	"io"
	"net/http"
	"strings"

	"whalegate/internal/config"
)

// 控制台填 Key 的 API。
//
// 用户机器上可能一个环境变量都没配（这正是最初的问题：项目跑起来但每个平台
// 都 disabled）。让用户去改 YAML 或设环境变量都要求他离开这个窗口；这里提供
// 一条「粘进去就能用」的路：key 加密存到本机 vault，下一次请求立即生效，不用
// 重启，也不会把明文留在 config.yaml 里。
//
// 三个端点：
//	GET    /api/keys            列出已保存的 key（只有名字和时间，没有明文）
//	POST   /api/keys            保存一条 {"platform","account","api_key"}
//	DELETE /api/keys?platform=&account=   删除

// keyRequest is the POST body.
type keyRequest struct {
	Platform string `json:"platform"`
	Account  string `json:"account"`
	APIKey   string `json:"api_key"`
}

// keyStatus is what POST/DELETE answer with, so the page can update one card
// without refetching the whole state.
type keyStatus struct {
	OK       bool   `json:"ok"`
	Platform string `json:"platform"`
	Account  string `json:"account"`
	HasKey   bool   `json:"has_key"`
	Enabled  bool   `json:"enabled"`
	Status   string `json:"status"`
	Message  string `json:"message,omitempty"`
}

// secretView is one row of GET /api/keys.
type secretView struct {
	Platform string `json:"platform"`
	Account  string `json:"account"`
	Updated  string `json:"updated,omitempty"`
}

func (c *console) handleKeys(w http.ResponseWriter, r *http.Request) {
	switch r.Method {
	case http.MethodGet:
		c.listKeys(w)
	case http.MethodPost:
		c.saveKey(w, r)
	case http.MethodDelete:
		c.deleteKey(w, r)
	default:
		w.Header().Set("Allow", "GET, POST, DELETE")
		writeError(w, http.StatusMethodNotAllowed, "method_not_allowed", "use GET, POST or DELETE")
	}
}

func (c *console) listKeys(w http.ResponseWriter) {
	if c.srv.vault == nil {
		writeJSON(w, http.StatusOK, map[string]any{"secrets": []secretView{}})
		return
	}
	refs, err := c.srv.vault.ListSecrets()
	if err != nil {
		writeError(w, http.StatusInternalServerError, "vault_error", "读取本机密钥存储失败: "+err.Error())
		return
	}
	out := make([]secretView, 0, len(refs))
	for _, ref := range refs {
		out = append(out, secretView{
			Platform: ref.Platform,
			Account:  ref.Name,
			Updated:  ref.UpdatedAt.UTC().Format("2006-01-02T15:04:05Z"),
		})
	}
	writeJSON(w, http.StatusOK, map[string]any{"secrets": out})
}

func (c *console) saveKey(w http.ResponseWriter, r *http.Request) {
	var req keyRequest
	if err := json.NewDecoder(io.LimitReader(r.Body, 64<<10)).Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid_request", "请求体不是合法 JSON: "+err.Error())
		return
	}
	req.Platform = strings.TrimSpace(req.Platform)
	req.Account = strings.TrimSpace(req.Account)
	key, err := pasteKey(req.APIKey)
	if err != nil {
		writeError(w, http.StatusBadRequest, "invalid_request", "api_key 无效："+err.Error())
		return
	}
	if key == "" {
		writeError(w, http.StatusBadRequest, "invalid_request", "api_key 不能为空")
		return
	}
	req.APIKey = key
	route := c.srv.byName[req.Platform]
	if route == nil {
		writeError(w, http.StatusNotFound, "unknown_platform", "没有名为 "+req.Platform+" 的平台")
		return
	}
	p := route.cfg
	if p.IsWebSession() {
		writeError(w, http.StatusBadRequest, "invalid_request",
			"这是浏览器登录型平台，请在卡片上点「登录」，不需要填 key")
		return
	}
	if p.Anonymous {
		writeError(w, http.StatusBadRequest, "invalid_request",
			"该平台配置为免 key（anonymous），请求本来就不带凭据；要改用 key 请编辑 config.yaml 的 auth 字段")
		return
	}
	acct, ok := pickAccount(p, req.Account)
	if !ok {
		writeError(w, http.StatusBadRequest, "invalid_request",
			"账号 "+req.Account+" 不存在；可选："+strings.Join(accountLabels(p), "、"))
		return
	}
	if c.srv.vault == nil {
		writeError(w, http.StatusServiceUnavailable, "vault_unavailable",
			"本机加密存储不可用，无法保存 key（可用环境变量代替）")
		return
	}
	if err := c.srv.vault.SaveSecret(p.Name, acct.Label, req.APIKey); err != nil {
		writeError(w, http.StatusInternalServerError, "vault_error", "保存失败: "+err.Error())
		return
	}
	c.srv.applyKeyState(route)
	disabled, reason := c.srv.routeState(route)
	c.srv.log.Info("api key saved from console", "platform", p.Name, "account", acct.Label)
	status := "ready"
	msg := ""
	if disabled {
		status = "unconfigured"
		msg = reason
	}
	writeJSON(w, http.StatusOK, keyStatus{
		OK: true, Platform: p.Name, Account: acct.Label,
		HasKey: true, Enabled: !disabled, Status: status, Message: msg,
	})
}

func (c *console) deleteKey(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	platform := strings.TrimSpace(q.Get("platform"))
	account := strings.TrimSpace(q.Get("account"))
	route := c.srv.byName[platform]
	if route == nil {
		writeError(w, http.StatusNotFound, "unknown_platform", "没有名为 "+platform+" 的平台")
		return
	}
	p := route.cfg
	acct, ok := pickAccount(p, account)
	if !ok {
		writeError(w, http.StatusBadRequest, "invalid_request",
			"账号 "+account+" 不存在；可选："+strings.Join(accountLabels(p), "、"))
		return
	}
	if c.srv.vault == nil {
		writeError(w, http.StatusServiceUnavailable, "vault_unavailable", "本机加密存储不可用")
		return
	}
	if err := c.srv.vault.DeleteSecret(p.Name, acct.Label); err != nil {
		writeError(w, http.StatusInternalServerError, "vault_error", "删除失败: "+err.Error())
		return
	}
	c.srv.applyKeyState(route)
	disabled, _ := c.srv.routeState(route)
	c.srv.log.Info("api key removed from console", "platform", p.Name, "account", acct.Label)
	hasKey, _ := c.srv.platformKeyState(p)
	status := "ready"
	if disabled {
		status = "unconfigured"
	}
	writeJSON(w, http.StatusOK, keyStatus{
		OK: true, Platform: p.Name, Account: acct.Label,
		HasKey: hasKey, Enabled: !disabled, Status: status,
	})
}

// pickAccount resolves a requested account label. An empty request means "the
// only account", which is the common single-credential platform; asking for a
// specific one on a platform that has several is an error rather than a guess.
func pickAccount(p *config.Platform, want string) (config.Account, bool) {
	if len(p.Accounts) == 0 {
		return config.Account{}, false
	}
	if want == "" {
		if len(p.Accounts) == 1 {
			return p.Accounts[0], true
		}
		return config.Account{}, false
	}
	for _, a := range p.Accounts {
		if a.Label == want {
			return a, true
		}
	}
	return config.Account{}, false
}

// accountLabels lists the account labels for the console.
func accountLabels(p *config.Platform) []string {
	out := make([]string, 0, len(p.Accounts))
	for _, a := range p.Accounts {
		out = append(out, a.Label)
	}
	return out
}

// platformKeyState reports whether any account has a usable credential, and
// which source wins ("config" beats "vault" only because it is the one the user
// can see in the file).
func (s *Server) platformKeyState(p *config.Platform) (has bool, source string) {
	source = "none"
	for _, a := range p.Accounts {
		switch s.accountKeySource(p, a) {
		case "config":
			return true, "config"
		case "vault":
			has, source = true, "vault"
		}
	}
	return has, source
}
