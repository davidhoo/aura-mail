package main

import (
	"strconv"
	"strings"
	"sync"
	"testing"
)

func TestParseNotificationClickMessageID(t *testing.T) {
	tests := []struct {
		name      string
		id        string
		wantID    string
		wantMatch bool
	}{
		{name: "标准新邮件通知", id: "mail-new-msg-123", wantID: "msg-123", wantMatch: true},
		{name: "前后空白", id: "  mail-new-msg-456  ", wantID: "msg-456", wantMatch: true},
		{name: "缺少邮件 ID", id: "mail-new-", wantMatch: false},
		{name: "只有空白邮件 ID", id: "mail-new-   ", wantMatch: false},
		{name: "非新邮件通知", id: "other-msg", wantMatch: false},
		{name: "空通知 ID", id: "", wantMatch: false},
		{name: "前缀大小写敏感", id: "MAIL-NEW-msg-789", wantMatch: false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			gotID, gotMatch := parseNotificationClickMessageID(tt.id)
			if gotMatch != tt.wantMatch || gotID != tt.wantID {
				t.Fatalf("parseNotificationClickMessageID(%q) = (%q, %v)，期望 (%q, %v)", tt.id, gotID, gotMatch, tt.wantID, tt.wantMatch)
			}
		})
	}
}

func TestNotificationClickBridgeBuffersUntilFrontendReady(t *testing.T) {
	var bridge notificationClickBridge
	if bridge.record("msg-1") {
		t.Fatal("前端就绪前的点击不应立即推送")
	}
	if got := bridge.markReady(); got != "msg-1" {
		t.Fatalf("前端就绪后应返回暂存的邮件 ID，实际 %q", got)
	}
	if got := bridge.markReady(); got != "" {
		t.Fatalf("暂存点击只能被取走一次，实际 %q", got)
	}
	if !bridge.record("msg-2") {
		t.Fatal("前端就绪后的点击应立即推送")
	}
}

func TestNotificationClickBridgeKeepsLatestPendingClick(t *testing.T) {
	var bridge notificationClickBridge
	bridge.record("msg-old")
	bridge.record("msg-latest")
	bridge.record("   ")
	if got := bridge.markReady(); got != "msg-latest" {
		t.Fatalf("启动期间多次点击应保留最后一次，实际 %q", got)
	}
}

func TestNotificationClickBridgeConcurrentRecord(t *testing.T) {
	var bridge notificationClickBridge
	var wg sync.WaitGroup
	for i := 0; i < 32; i++ {
		wg.Add(1)
		go func(index int) {
			defer wg.Done()
			bridge.record("msg-" + strconv.Itoa(index))
		}(i)
	}
	wg.Wait()
	if got := bridge.markReady(); !strings.HasPrefix(got, "msg-") {
		t.Fatalf("并发点击后应保留其中一封邮件 ID，实际 %q", got)
	}
}

func TestLocateMessageReturnsSummaryAndFolder(t *testing.T) {
	store, err := openMailStore(t.TempDir())
	if err != nil {
		t.Fatalf("打开数据库失败：%v", err)
	}
	defer store.Close()

	acc := Account{
		ID:       "acc-locate",
		Label:    "测试账号",
		Email:    "user@example.com",
		Provider: ProviderExchangeEWS,
		Endpoint: "https://mail.example.com/EWS/Exchange.asmx",
	}
	if err := store.UpsertAccount(acc); err != nil {
		t.Fatalf("写入账号失败：%v", err)
	}
	folder := Folder{
		ID:          "fld-inbox",
		AccountID:   acc.ID,
		RemoteID:    "remote-inbox",
		DisplayName: "收件箱",
		FolderType:  "inbox",
	}
	if err := store.UpsertFolders([]Folder{folder}); err != nil {
		t.Fatalf("写入文件夹失败：%v", err)
	}
	msg := MessageSummary{
		ID:         "msg-locate-1",
		AccountID:  acc.ID,
		FolderID:   folder.ID,
		RemoteID:   "remote-msg-1",
		Subject:    "测试邮件",
		SenderName: "发件人",
		ReceivedAt: 1000,
	}
	if err := store.UpsertMessageSummaries([]MessageSummary{msg}); err != nil {
		t.Fatalf("写入邮件失败：%v", err)
	}
	svc := &MailService{store: store}

	location, err := svc.LocateMessage(msg.ID)
	if err != nil {
		t.Fatalf("定位已存在邮件不应失败：%v", err)
	}
	if location.Message.ID != msg.ID || location.Message.FolderID != folder.ID {
		t.Fatalf("返回的邮件摘要不正确：%+v", location.Message)
	}
	if location.Folder.ID != folder.ID || location.Folder.FolderType != "inbox" {
		t.Fatalf("返回的文件夹不正确：%+v", location.Folder)
	}

	if _, err := svc.LocateMessage("msg-missing"); err == nil {
		t.Fatal("定位不存在的邮件应返回错误")
	} else if !strings.Contains(err.Error(), "删除") {
		t.Fatalf("定位失败应返回友好中文提示，实际 %q", err.Error())
	}
	if _, err := svc.LocateMessage("  "); err == nil {
		t.Fatal("空邮件 ID 应返回错误")
	}
}
