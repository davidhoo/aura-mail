package main

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"
)

func TestNormalizeMailPassword(t *testing.T) {
	if got := normalizeMailPassword("abcd efgh ijkl mnop"); got != "abcdefghijklmnop" {
		t.Fatalf("应用专用密码的空格应去掉：%q", got)
	}
	if got := normalizeMailPassword("has a space"); got != "has a space" {
		t.Fatalf("普通密码里的空格应保留：%q", got)
	}
}

func TestXOAuth2InitialResponse(t *testing.T) {
	mech, ir, err := newXOAuth2Client("user@example.com", "token-value").Start()
	if err != nil || mech != "XOAUTH2" {
		t.Fatalf("机制不正确：%s %v", mech, err)
	}
	if string(ir) != "user=user@example.com\x01auth=Bearer token-value\x01\x01" {
		t.Fatalf("初始响应不正确：%q", ir)
	}
}

func TestIMAPOAuthCodeExchange(t *testing.T) {
	payload, _ := json.Marshal(map[string]string{"email": "user@example.com", "name": "User"})
	idToken := "hdr." + base64.RawURLEncoding.EncodeToString(payload) + ".sig"
	var sawVerifier string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/authorize":
			q := r.URL.Query()
			if q.Get("code_challenge_method") != "S256" || q.Get("code_challenge") == "" || q.Get("state") == "" {
				t.Errorf("授权请求缺少 PKCE：%s", r.URL.RawQuery)
			}
			http.Redirect(w, r, q.Get("redirect_uri")+"?code=auth-code&state="+url.QueryEscape(q.Get("state")), http.StatusFound)
		case "/token":
			_ = r.ParseForm()
			sawVerifier = r.Form.Get("code_verifier")
			if r.Form.Get("code") != "auth-code" || r.Form.Get("grant_type") != "authorization_code" || r.Form.Get("client_secret") != "test-secret" {
				t.Errorf("换令牌请求不正确：%v", r.Form)
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"access_token":  "access-1",
				"refresh_token": "refresh-1",
				"expires_in":    3600,
				"id_token":      idToken,
			})
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	tok, err := performIMAPOAuth(ctx, "client-id", "test-secret", imapOAuthEndpoints{
		Authorize: srv.URL + "/authorize",
		Token:     srv.URL + "/token",
		Scope:     "https://mail.google.com/",
		Google:    true,
	}, func(raw string) error {
		resp, err := http.Get(raw)
		if resp != nil {
			resp.Body.Close()
		}
		return err
	}, srv.Client())
	if err != nil {
		t.Fatalf("授权失败：%v", err)
	}
	if tok.AccessToken != "access-1" || tok.RefreshToken != "refresh-1" || tok.Email != "user@example.com" || tok.Name != "User" {
		t.Fatalf("令牌不正确：%+v", tok)
	}
	if len(sawVerifier) < 40 {
		t.Fatalf("没有回传 PKCE verifier：%q", sawVerifier)
	}

	refreshSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = r.ParseForm()
		if r.Form.Get("grant_type") != "refresh_token" || r.Form.Get("refresh_token") != "refresh-1" {
			t.Errorf("续期请求不正确：%v", r.Form)
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"access_token": "access-2", "expires_in": 1200})
	}))
	defer refreshSrv.Close()
	// 续期走真实端点选择；这里只验证 google 租户会选到 Google 的令牌地址，故直接测交换函数
	refreshed, err := exchangeIMAPOAuthCode(ctx, refreshSrv.Client(), imapOAuthEndpoints{Token: refreshSrv.URL}, url.Values{
		"client_id":     {"client-id"},
		"grant_type":    {"refresh_token"},
		"refresh_token": {"refresh-1"},
	})
	if err != nil || refreshed.AccessToken != "access-2" || refreshed.ExpiresIn != 1200 {
		t.Fatalf("续期不正确：%+v %v", refreshed, err)
	}
	if strings.Contains(refreshed.AccessToken, "\n") {
		t.Fatalf("令牌含换行")
	}
}
