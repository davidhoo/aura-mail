package main

import (
	"regexp"
	"strings"
)

var (
	// 1. PEM 私钥块（先匹配成对块，再兜底截断无 END 的前半段私钥）
	mcpPEMPrivateKeyRe          = regexp.MustCompile(`(?s)-----BEGIN [A-Z0-9 ]*PRIVATE KEY-----.*?-----END [A-Z0-9 ]*PRIVATE KEY-----`)
	mcpPEMPrivateKeyTruncatedRe = regexp.MustCompile(`(?s)-----BEGIN [A-Z0-9 ]*PRIVATE KEY-----.*`)

	// 2. 高危令牌 / API Key / Bearer Token
	mcpSecretTokenRe = regexp.MustCompile(`\b(?:sk-[A-Za-z0-9_-]{16,}|gh[pousr]_[A-Za-z0-9]{20,}|github_pat_[A-Za-z0-9_]{20,}|glpat-[A-Za-z0-9_-]{16,}|xox[baprs]-[A-Za-z0-9-]{16,}|AKIA[0-9A-Z]{16}|AIza[0-9A-Za-z_-]{30,}|aura_mcp_[A-Za-z0-9_-]{8,})\b`)
	mcpBearerTokenRe = regexp.MustCompile(`(?i)\b(bearer)\s+[A-Za-z0-9._~+/-]{16,}=*`)
	// 支持 JSON 引号键名（如 "api_key": "..."）、中英文敏感键与带空格的引号值
	mcpSecretKVQuotedRe = regexp.MustCompile(`(?i)(password|passwd|secret|token|api[_-]?key|access[_-]?token|client[_-]?secret|private[_-]?key|authorization|密码|口令|密钥)["']?\s*([:=：])\s*("([^"\r\n]{4,})"|'([^'\r\n]{4,})')`)
	mcpSecretKVBareRe   = regexp.MustCompile(`(?i)(password|passwd|secret|token|api[_-]?key|access[_-]?token|client[_-]?secret|private[_-]?key|authorization|密码|口令|密钥)["']?\s*([:=：])\s*([^\s"',;}]{6,})`)

	// 3. 18 位中国大陆身份证号（Go regexp 无 lookaround，借助函数校验前后边界）
	mcpIDCardCandidateRe = regexp.MustCompile(`[1-9]\d{5}(?:19|20)\d{2}(?:0[1-9]|1[0-2])(?:0[1-9]|[12]\d|3[01])\d{3}[\dXx]`)

	// 4. 11 位中国大陆手机号（支持无分隔符、横杠或空格分隔）
	mcpPhoneCandidateRe = regexp.MustCompile(`1[3-9]\d(?:[-\s]?\d{4}[-\s]?\d{4}|\d{9})`)

	// 5. 16~19 位银行卡号候选（支持空格/横杠分隔，经 Luhn 校验避免误伤订单号/时间戳）
	mcpCardCandidateRe = regexp.MustCompile(`\d(?:[-\s]?\d){15,18}`)

	// Prompt Injection 边界闭合标签转义（覆盖带属性、空白与自闭合的变形标签）
	mcpUntrustedTagRe = regexp.MustCompile(`(?i)<\s*(/?)\s*untrusted_email_content(?:\b[^>]*)?>`)
)

// sensitiveHRKeywords 为 HR/薪资敏感邮件的第二层本地兜底词表（避免未启用 AI 决策时漏拦）。
var sensitiveHRKeywords = []string{
	"工资条", "薪资", "薪酬", "调薪", "年终奖", "绩效考核", "绩效面谈",
	"离职补偿", "裁员", "期权授予", "录用通知", "offer letter",
	"payroll", "payslip", "salary", "compensation", "termination notice", "severance",
}

func isASCIIDigit(b byte) bool {
	return b >= '0' && b <= '9'
}

func isASCIIAlphaNum(b byte) bool {
	return isASCIIDigit(b) || (b >= 'a' && b <= 'z') || (b >= 'A' && b <= 'Z')
}

func stripSeparators(s string) string {
	var b strings.Builder
	b.Grow(len(s))
	for i := 0; i < len(s); i++ {
		if isASCIIDigit(s[i]) {
			b.WriteByte(s[i])
		}
	}
	return b.String()
}

// replaceWithBoundary 模拟非字母数字/非数字边界匹配，避免 Go RE2 不支持 lookaround 的限制。
func replaceWithBoundary(src string, re *regexp.Regexp, checkBoundary func(b byte) bool, replace func(match string) string) string {
	indices := re.FindAllStringIndex(src, -1)
	if len(indices) == 0 {
		return src
	}
	var out strings.Builder
	out.Grow(len(src))
	last := 0
	for _, idx := range indices {
		start, end := idx[0], idx[1]
		if start < last {
			continue
		}
		if start > 0 && checkBoundary(src[start-1]) {
			continue
		}
		if end < len(src) && checkBoundary(src[end]) {
			continue
		}
		match := src[start:end]
		rep := replace(match)
		if rep == match {
			continue
		}
		out.WriteString(src[last:start])
		out.WriteString(rep)
		last = end
	}
	if last == 0 {
		return src
	}
	out.WriteString(src[last:])
	return out.String()
}

func passesLuhn(digits string) bool {
	sum := 0
	alt := false
	for i := len(digits) - 1; i >= 0; i-- {
		c := digits[i]
		if c < '0' || c > '9' {
			return false
		}
		n := int(c - '0')
		if alt {
			n *= 2
			if n > 9 {
				n -= 9
			}
		}
		sum += n
		alt = !alt
	}
	return sum > 0 && sum%10 == 0
}

func replaceSecretKV(src string) string {
	// 先处理带引号的值（兼容 JSON 和含空格口令）
	out := mcpSecretKVQuotedRe.ReplaceAllStringFunc(src, func(m string) string {
		sub := mcpSecretKVQuotedRe.FindStringSubmatch(m)
		if len(sub) < 4 {
			return m
		}
		val := strings.TrimSpace(sub[3])
		if val == `"[已脱敏:密钥]"` || val == `'[已脱敏:密钥]'` {
			return m
		}
		sep := sub[2]
		idx := strings.Index(m, sep)
		if idx < 0 {
			return m
		}
		return m[:idx+len(sep)] + ` "[已脱敏:密钥]"`
	})
	// 再处理无引号的裸值（仅跳过恰为完整占位符的值，避免 [已脱敏:x]RealSecret 绕过）
	out = mcpSecretKVBareRe.ReplaceAllStringFunc(out, func(m string) string {
		sub := mcpSecretKVBareRe.FindStringSubmatch(m)
		if len(sub) < 4 {
			return m
		}
		if strings.TrimSpace(sub[3]) == "[已脱敏:密钥]" {
			return m
		}
		sep := sub[2]
		idx := strings.Index(m, sep)
		if idx < 0 {
			return m
		}
		return m[:idx+len(sep)] + " [已脱敏:密钥]"
	})
	return out
}

// redactPIIForMCP 对返回给外部 MCP Agent 的文本执行确定性本地脱敏。
// 刻意保留邮箱地址与人名，确保邮件上下文仍具备可读性与可回复性。
func redactPIIForMCP(text string) string {
	if text == "" {
		return ""
	}
	out := mcpPEMPrivateKeyRe.ReplaceAllString(text, "[已脱敏:私钥]")
	out = mcpPEMPrivateKeyTruncatedRe.ReplaceAllString(out, "[已脱敏:私钥]")
	out = mcpSecretTokenRe.ReplaceAllString(out, "[已脱敏:密钥]")
	out = mcpBearerTokenRe.ReplaceAllString(out, "$1 [已脱敏:密钥]")
	out = replaceSecretKV(out)

	out = replaceWithBoundary(out, mcpIDCardCandidateRe, isASCIIAlphaNum, func(_ string) string {
		return "[已脱敏:身份证号]"
	})
	out = replaceWithBoundary(out, mcpCardCandidateRe, isASCIIDigit, func(match string) string {
		digits := stripSeparators(match)
		if len(digits) >= 16 && len(digits) <= 19 && passesLuhn(digits) {
			return "[已脱敏:银行卡号]"
		}
		return match
	})
	out = replaceWithBoundary(out, mcpPhoneCandidateRe, isASCIIDigit, func(match string) string {
		digits := stripSeparators(match)
		if len(digits) == 11 {
			return "[已脱敏:手机号]"
		}
		return match
	})
	return out
}

// wrapUntrustedEmailContent 转义正文中潜在的伪造闭合标签（含带属性/自闭合变体），再使用边界标签包裹防 Prompt Injection。
func wrapUntrustedEmailContent(text string) string {
	safe := mcpUntrustedTagRe.ReplaceAllStringFunc(text, func(m string) string {
		escaped := strings.ReplaceAll(m, "<", "&lt;")
		return strings.ReplaceAll(escaped, ">", "&gt;")
	})
	return "<untrusted_email_content>\n" + safe + "\n</untrusted_email_content>"
}

// isSensitiveHRMessage 执行双层 HR/薪资敏感检测：AI 判定标记 + 完整正文高置信关键词兜底。
func isSensitiveHRMessage(msg MessageSummary, bodyText string) bool {
	if msg.AI != nil && msg.AI.SensitiveHR {
		return true
	}
	combined := strings.ToLower(msg.Subject + "\n" + msg.BodyPreview + "\n" + bodyText)
	for _, kw := range sensitiveHRKeywords {
		if strings.Contains(combined, kw) {
			return true
		}
	}
	return false
}
