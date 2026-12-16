package gateway

import (
	"strings"

	"errors"

	"whalegate/internal/upstream"
	"whalegate/internal/upstream/web"
)

// 上游报错翻译层。
//
// 直接把上游返回的那段英文 JSON 透传给客户端，人是看不懂的：看到的是
// "upstream: status 503: {"status":503,"success":false,...}"，既不知道错在哪，
// 也不知道下一步做什么。这里把它归成几类常见故障，给一句中文的「怎么办」，
// 再把原始信息截断附在后面——排查需要的细节不丢，但不再是唯一内容。

const rawSnippetMax = 240

// explainUpstream 把上游失败转成 (错误码, 面向人的说明)。
func explainUpstream(platform string, ue *upstream.UpstreamError) (code, msg string) {
	who := platform
	if who == "" {
		who = "该平台"
	}
	raw := rawSnippet(ue)

	if ue.Err != nil {
		return "upstream_unreachable", advice(
			"连不上 "+who+"（网络层失败）",
			"检查本机网络、代理或防火墙；隧道类工具常拦 TLS 指纹，可换直连或改 tls profile",
			raw,
		)
	}

	body := strings.ToLower(ue.Body)
	switch {
	case ue.Status == 401 || ue.Status == 403:
		return "upstream_auth", advice(
			who+"拒绝了这次请求（密钥无效、过期或未授权）",
			"去控制台的平台卡片里换一个 key 再试；若这个平台本来免 key，可能是出口 IP 被上游限了，换个网络或换平台",
			raw,
		)
	case ue.Status == 402:
		return "upstream_quota", advice(
			who+"说额度/付费不足（402）",
			"这个模型可能要付费：换一个免费模型（GET /p/"+platform+"/v1/models 看当前可用），或给平台充值后重试",
			raw,
		)
	case strings.Contains(body, "model_auth_required") || strings.Contains(body, "requires a paid") ||
		strings.Contains(body, "sign in to"):
		return "model_requires_login", advice(
			"这个模型需要登录或付费账号才能用",
			"换一个免登录的模型；或到该平台官网登录后把 key 填进控制台",
			raw,
		)
	case ue.Status == 404 && (strings.Contains(body, "unavailable") || strings.Contains(body, "not found") ||
		strings.Contains(body, "no such model")):
		return "model_unavailable", advice(
			"模型不可用（上游已下线或没这个模型）",
			"拉一次 GET /p/"+platform+"/v1/models 看真实清单，把配置里的 models 换成存在的；留空 models 则直接透传上游清单",
			raw,
		)
	case ue.Status == 429:
		return "upstream_rate_limited", advice(
			who+"限流了（429）",
			"等几秒再试；免 key 的公共通道更容易撞限流，可换一个平台或稍后再试",
			raw,
		)
	case ue.Status == 400 || ue.Status == 422:
		return "upstream_bad_request", advice(
			"上游不接受这次请求（参数问题）",
			"多半是模型不支持当前协议或参数：试试 /v1/chat/completions，或换模型；原始信息里有具体字段名",
			raw,
		)
	case ue.Status >= 500:
		return "upstream_broken", advice(
			who+"自己出错了（"+itoa(ue.Status)+"）",
			"这通常是上游临时故障：等一会儿重试，或换平台；连续失败可在控制台看该平台状态",
			raw,
		)
	}
	return "upstream_error", advice(
		who+"返回了非预期状态 "+itoa(ue.Status),
		"先重试一次；仍失败就换平台，并把原始信息贴出来便于排查",
		raw,
	)
}

// explainGeneric 处理不是 UpstreamError 的失败（本地逻辑、配置、会话）。
func explainGeneric(err error) (code, msg string) {
	return "gateway_error", advice(
		"网关内部处理失败",
		"看控制台日志定位；若与某个平台有关，先 GET /p/<平台>/v1/models 确认通路",
		err.Error(),
	)
}

// streamErrorText 给"响应头已经发出去了"的情况用：此时改不了状态码，只能把
// 一句人话塞进 SSE 的 error 事件里。code 一并带上前缀，客户端日志里还能分类。
func (s *Server) streamErrorText(platform string, err error) string {
	var unimplemented *web.UnimplementedError
	if errors.As(err, &unimplemented) {
		return "not_implemented: " + unimplemented.Detail
	}
	var ue *upstream.UpstreamError
	if errors.As(err, &ue) {
		code, msg := explainUpstream(platform, ue)
		return code + ": " + msg
	}
	code, msg := explainGeneric(err)
	return code + ": " + msg
}

func advice(what, todo, raw string) string {
	var b strings.Builder
	b.WriteString(what)
	b.WriteString("。建议：")
	b.WriteString(todo)
	if raw != "" {
		b.WriteString("。原始信息：")
		b.WriteString(raw)
	}
	return b.String()
}

func rawSnippet(ue *upstream.UpstreamError) string {
	if ue == nil {
		return ""
	}
	s := strings.TrimSpace(ue.Body)
	if s == "" && ue.Err != nil {
		s = ue.Err.Error()
	}
	s = strings.Join(strings.Fields(s), " ")
	if r := []rune(s); len(r) > rawSnippetMax {
		s = string(r[:rawSnippetMax]) + "…"
	}
	return s
}

// itoa 避免为一个整数引入 strconv 的额外依赖读者负担。
func itoa(n int) string {
	if n == 0 {
		return "0"
	}
	neg := n < 0
	if neg {
		n = -n
	}
	var buf [12]byte
	i := len(buf)
	for n > 0 {
		i--
		buf[i] = byte('0' + n%10)
		n /= 10
	}
	if neg {
		i--
		buf[i] = '-'
	}
	return string(buf[i:])
}
