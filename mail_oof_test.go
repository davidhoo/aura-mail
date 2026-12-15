package main

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func TestOofSettingsEWSAndEAS(t *testing.T) {
	var ewsSetBody string
	ewsServer := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		body := string(raw)
		w.Header().Set("Content-Type", "text/xml; charset=utf-8")
		switch {
		case strings.Contains(body, "GetUserOofSettingsRequest"):
			_, _ = w.Write([]byte(`<s:Envelope xmlns:s="http://schemas.xmlsoap.org/soap/envelope/"><s:Body><GetUserOofSettingsResponse><ResponseMessage ResponseClass="Success"><ResponseCode>NoError</ResponseCode></ResponseMessage><OofSettings><OofState>Scheduled</OofState><ExternalAudience>Known</ExternalAudience><Duration><StartTime>2026-12-20T00:00:00</StartTime><EndTime>2026-12-27T00:00:00</EndTime></Duration><InternalReply><Message>休假中，紧急请电话</Message></InternalReply><ExternalReply><Message>外部回复</Message></ExternalReply></OofSettings></GetUserOofSettingsResponse></s:Body></s:Envelope>`))
		case strings.Contains(body, "SetUserOofSettingsRequest"):
			ewsSetBody = body
			_, _ = w.Write([]byte(`<s:Envelope xmlns:s="http://schemas.xmlsoap.org/soap/envelope/"><s:Body><SetUserOofSettingsResponse><ResponseMessage ResponseClass="Success"><ResponseCode>NoError</ResponseCode></ResponseMessage></SetUserOofSettingsResponse></s:Body></s:Envelope>`))
		default:
			w.WriteHeader(http.StatusBadRequest)
		}
	}))
	defer ewsServer.Close()

	var easSet *wbNode
	easServer := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		req, err := wbxmlDecode(raw)
		if err != nil {
			t.Fatalf("解码 EAS Settings 请求失败：%v", err)
		}
		oof := req.child("Oof")
		var resp *wbNode
		if oof.child("Get") != nil {
			resp = wbElem(cpSettings, "Settings",
				wbText(cpSettings, "Status", "1"),
				wbElem(cpSettings, "Oof",
					wbElem(cpSettings, "Get",
						wbText(cpSettings, "OofState", "1"),
						wbElem(cpSettings, "OofMessage",
							wbElem(cpSettings, "AppliesToInternal"),
							wbText(cpSettings, "Enabled", "1"),
							wbText(cpSettings, "ReplyMessage", "EAS 内部回复"),
						),
						wbElem(cpSettings, "OofMessage",
							wbElem(cpSettings, "AppliesToExternalUnknown"),
							wbText(cpSettings, "Enabled", "1"),
							wbText(cpSettings, "ReplyMessage", "EAS 外部回复"),
						),
					),
				),
			)
		} else {
			easSet = oof.child("Set")
			resp = wbElem(cpSettings, "Settings", wbText(cpSettings, "Status", "1"))
		}
		out, _ := wbxmlEncode(resp)
		w.Header().Set("Content-Type", "application/vnd.ms-sync.wbxml")
		_, _ = w.Write(out)
	}))
	defer easServer.Close()

	ews := newEWSClient(ewsServer.Client().Transport)
	got, err := ews.GetOofSettings(context.Background(), ewsServer.URL+"/EWS/Exchange.asmx", EWSAuthBasic, "u", "p", "me@corp.internal")
	if err != nil || got.State != "scheduled" || got.InternalReply != "休假中，紧急请电话" || !got.ExternalOn || got.ExternalAll || got.EndTime <= got.StartTime {
		t.Fatalf("EWS 读取外出回复不符合预期：%+v err=%v", got, err)
	}
	want := OofSettings{State: "scheduled", InternalReply: "内部", ExternalReply: "外部", ExternalOn: true, ExternalAll: true,
		StartTime: time.Date(2026, 12, 20, 0, 0, 0, 0, time.UTC).UnixMilli(), EndTime: time.Date(2026, 12, 27, 0, 0, 0, 0, time.UTC).UnixMilli()}
	if err := ews.SetOofSettings(context.Background(), ewsServer.URL+"/EWS/Exchange.asmx", EWSAuthBasic, "u", "p", "me@corp.internal", want); err != nil {
		t.Fatalf("EWS 保存外出回复失败：%v", err)
	}
	if !strings.Contains(ewsSetBody, "<t:OofState>Scheduled</t:OofState>") || !strings.Contains(ewsSetBody, "<t:ExternalAudience>All</t:ExternalAudience>") || !strings.Contains(ewsSetBody, "2026-12-20T00:00:00") {
		t.Fatalf("EWS 保存请求内容不符合预期：%s", ewsSetBody)
	}

	eas := newEASClient(easServer.Client())
	g2, err := eas.GetOofSettings(context.Background(), easServer.URL, "u", "p", "DEV", "14.1", "1", nil)
	if err != nil || g2.State != "enabled" || g2.InternalReply != "EAS 内部回复" || !g2.ExternalOn || !g2.ExternalAll {
		t.Fatalf("EAS 读取外出回复不符合预期：%+v err=%v", g2, err)
	}
	if err := eas.SetOofSettings(context.Background(), easServer.URL, "u", "p", "DEV", "14.1", "1", want, nil); err != nil {
		t.Fatalf("EAS 保存外出回复失败：%v", err)
	}
	if easSet == nil || easSet.childText("OofState") != "2" || easSet.childText("StartTime") == "" {
		t.Fatalf("EAS 保存请求不符合预期：%+v", easSet)
	}
}
