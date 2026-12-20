package main

import (
	"bytes"
	"encoding/json"
	"net"
	"net/http"
	"path/filepath"
	"strings"
	"sync"
	"testing"
)

func newTestMCPService(t *testing.T) (*MailService, *MailStore) {
	t.Helper()
	store, err := openMailStore(filepath.Join(t.TempDir(), "maildata"))
	if err != nil {
		t.Fatalf("打开测试数据库失败：%v", err)
	}
	svc := &MailService{
		store: store,
		creds: newCredentialStoreWithBackend(newMemorySecretBackend()),
	}
	t.Cleanup(func() {
		_ = svc.Close()
	})
	return svc, store
}

func startTestMCPHTTP(t *testing.T, svc *MailService) (endpoint, token string, port int) {
	t.Helper()
	cfg := defaultMCPConfig()
	cfg.Enabled = true
	for _, p := range []int{45327, 45328, 45329} {
		cfg.Port = p
		if _, err := svc.SaveMCPConfig(cfg); err == nil {
			tok, err := svc.creds.LoadMCPToken()
			if err != nil || tok == "" {
				t.Fatalf("获取测试 MCP Token 失败：%v", err)
			}
			_, listenAddr, _ := svc.mcpState().snapshot()
			return "http://" + listenAddr + "/mcp", tok, p
		}
	}
	t.Fatal("无法启动测试 Local MCP Server")
	return "", "", 0
}

func postMCPRequest(t *testing.T, endpoint, hostOverride, origin, authHeader string, body any) *http.Response {
	t.Helper()
	raw, err := json.Marshal(body)
	if err != nil {
		t.Fatalf("序列化请求失败：%v", err)
	}
	req, err := http.NewRequest(http.MethodPost, endpoint, bytes.NewReader(raw))
	if err != nil {
		t.Fatalf("构造请求失败：%v", err)
	}
	req.Header.Set("Content-Type", "application/json")
	if hostOverride != "" {
		req.Host = hostOverride
	}
	if origin != "" {
		req.Header.Set("Origin", origin)
	}
	if authHeader != "" {
		req.Header.Set("Authorization", authHeader)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("发送请求失败：%v", err)
	}
	return resp
}

func TestMCPServerSecurityGuardrailsAndTokenRotation(t *testing.T) {
	svc, store := newTestMCPService(t)
	endpoint, token, activePort := startTestMCPHTTP(t, svc)

	if !strings.HasPrefix(endpoint, "http://127.0.0.1:") {
		t.Fatalf("必须仅监听 127.0.0.1，实际为：%s", endpoint)
	}

	initReq := map[string]any{
		"jsonrpc": "2.0",
		"id":      1,
		"method":  "initialize",
		"params": map[string]any{
			"protocolVersion": "2025-03-26",
			"clientInfo":      map[string]any{"name": strings.Repeat("agent-", 30)},
		},
	}

	// 0. 非 POST 必须返回 405
	getReq, _ := http.NewRequest(http.MethodGet, endpoint, nil)
	getResp, err := http.DefaultClient.Do(getReq)
	if err != nil {
		t.Fatalf("发送 GET 失败：%v", err)
	}
	_ = getResp.Body.Close()
	if getResp.StatusCode != http.StatusMethodNotAllowed {
		t.Fatalf("GET 应返回 405，实际 %d", getResp.StatusCode)
	}

	// 1. 非回环 Host 与非法端口 Host 必须 403 拦截
	for _, badHost := range []string{"evil.example.com", "127.0.0.1:abc", "127.0.0.1:", "127.0.0.1:+41327"} {
		resp := postMCPRequest(t, endpoint, badHost, "", "Bearer "+token, initReq)
		_ = resp.Body.Close()
		if resp.StatusCode != http.StatusForbidden {
			t.Fatalf("非法 Host %q 应返回 403，实际 %d", badHost, resp.StatusCode)
		}
	}

	// 2. 携带 Origin 头（包括 Origin: null）必须 403 拦截
	for _, badOrigin := range []string{"https://attacker.example.com", "null"} {
		resp := postMCPRequest(t, endpoint, "", badOrigin, "Bearer "+token, initReq)
		_ = resp.Body.Close()
		if resp.StatusCode != http.StatusForbidden {
			t.Fatalf("携带 Origin=%q 应返回 403，实际 %d", badOrigin, resp.StatusCode)
		}
	}

	// 3. 错误 Token 必须 401 拦截
	resp := postMCPRequest(t, endpoint, "", "", "Bearer wrong-token", initReq)
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("错误 Token 应返回 401，实际 %d", resp.StatusCode)
	}

	// 4. 超过 1MB 请求体必须返回 413
	hugeReq, _ := http.NewRequest(http.MethodPost, endpoint, bytes.NewReader(bytes.Repeat([]byte("a"), mcpMaxRequestBytes+16)))
	hugeReq.Header.Set("Authorization", "Bearer "+token)
	hugeResp, err := http.DefaultClient.Do(hugeReq)
	if err != nil {
		t.Fatalf("发送超大请求失败：%v", err)
	}
	_ = hugeResp.Body.Close()
	if hugeResp.StatusCode != http.StatusRequestEntityTooLarge {
		t.Fatalf("超大请求应返回 413，实际 %d", hugeResp.StatusCode)
	}

	// 5. 合法 initialize、tools/list、resources/list
	resp = postMCPRequest(t, endpoint, "", "", "Bearer "+token, initReq)
	sid := resp.Header.Get("Mcp-Session-Id")
	var initResp jsonRPCResponse
	_ = json.NewDecoder(resp.Body).Decode(&initResp)
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK || sid == "" || initResp.Error != nil {
		t.Fatalf("合法 initialize 失败：status=%d sid=%q err=%+v", resp.StatusCode, sid, initResp.Error)
	}
	if len([]rune(svc.mcpState().lookupSessionClient(sid))) > 65 {
		t.Fatalf("会话 clientName 未截断")
	}

	resp = postMCPRequest(t, endpoint, "", "", "Bearer "+token, map[string]any{
		"jsonrpc": "2.0",
		"id":      2,
		"method":  "tools/list",
	})
	var listResp struct {
		Result struct {
			Tools []struct {
				Name string `json:"name"`
			} `json:"tools"`
		} `json:"result"`
	}
	_ = json.NewDecoder(resp.Body).Decode(&listResp)
	_ = resp.Body.Close()
	if len(listResp.Result.Tools) != 6 {
		t.Fatalf("应仅暴露 6 个受控工具，实际 %d", len(listResp.Result.Tools))
	}
	for _, tool := range listResp.Result.Tools {
		low := strings.ToLower(tool.Name)
		if strings.Contains(low, "send") || strings.Contains(low, "delete") || strings.Contains(low, "move") {
			t.Fatalf("严禁暴露高风险工具：%s", tool.Name)
		}
	}

	// 6. 原子切换端口失败：占用一个临时端口后尝试切换，原健康服务与持久化端口必须不受影响
	busyLn, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("占用临时端口失败：%v", err)
	}
	defer busyLn.Close()
	busyPort := busyLn.Addr().(*net.TCPAddr).Port

	badCfg, _ := svc.GetMCPConfig()
	badCfg.Port = busyPort
	if _, err := svc.SaveMCPConfig(badCfg); err == nil {
		t.Fatal("切换到已被占用端口应返回错误")
	}
	afterFail, _ := svc.GetMCPConfig()
	if !afterFail.Running || afterFail.Port != activePort {
		t.Fatalf("端口切换失败后原健康服务与端口必须保留：%+v (期望端口 %d)", afterFail, activePort)
	}

	// 7. 并发 RotateMCPToken 与 SaveMCPConfig 不得引发竞态或复活旧 Token
	var wg sync.WaitGroup
	for i := 0; i < 4; i++ {
		wg.Add(2)
		go func() {
			defer wg.Done()
			_, _ = svc.RotateMCPToken()
		}()
		go func() {
			defer wg.Done()
			c, _ := svc.GetMCPConfig()
			_, _ = svc.SaveMCPConfig(c)
		}()
	}
	wg.Wait()

	finalTok, err := svc.creds.LoadMCPToken()
	if err != nil || finalTok == "" || finalTok == token {
		t.Fatalf("并发轮换后 Token 应已更新")
	}
	if got := svc.mcpState().getToken(); got != finalTok {
		t.Fatalf("内存 Token 与钥匙串不一致，可能发生了旧 Token 复活竞态")
	}

	resp = postMCPRequest(t, endpoint, "", "", "Bearer "+token, map[string]any{
		"jsonrpc": "2.0",
		"id":      3,
		"method":  "ping",
	})
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("轮换后旧 Token 应立即返回 401，实际 %d", resp.StatusCode)
	}
	if gotClient := svc.mcpState().lookupSessionClient(sid); gotClient != "mcp-client" {
		t.Fatalf("轮换 Token 后旧会话应已被清空，实际 %q", gotClient)
	}

	// 8. 审计日志应记录放行与拦截，且绝不含明文 Token
	logs, err := store.ListMCPAuditLogs(50)
	if err != nil || len(logs) < 4 {
		t.Fatalf("审计日志数量不符合预期：len=%d err=%v", len(logs), err)
	}
	for _, l := range logs {
		if strings.Contains(l.TargetSummary, token) || strings.Contains(l.Reason, token) {
			t.Fatalf("审计日志泄漏了明文 Token：%+v", l)
		}
	}
}
