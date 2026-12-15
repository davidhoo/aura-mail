package main

import (
	"context"
	"encoding/xml"
	"errors"
	"fmt"
	"strings"
	"time"
)

// OofSettings 是 Exchange 外出自动回复（Out of Office）设置，EWS 与 EAS 双通道统一模型。
type OofSettings struct {
	State         string `json:"state"`         // disabled | enabled | scheduled
	InternalReply string `json:"internalReply"` // 内部同事自动回复正文（纯文本）
	ExternalReply string `json:"externalReply"` // 外部发件人自动回复正文（纯文本）
	ExternalAll   bool   `json:"externalAll"`   // true：回复所有外部发件人；false：仅回复通讯录联系人（EWS Known）
	ExternalOn    bool   `json:"externalOn"`    // 是否启用对外部发件人的自动回复
	StartTime     int64  `json:"startTime"`     // 计划模式起始（Unix 毫秒）
	EndTime       int64  `json:"endTime"`       // 计划模式结束（Unix 毫秒）
}

func formatOofTime(ms int64) string {
	if ms <= 0 {
		return time.Now().UTC().Format("2006-01-02T15:04:05")
	}
	return time.UnixMilli(ms).UTC().Format("2006-01-02T15:04:05")
}

// GetOofSettings 通过 EWS GetUserOofSettings 读取外出自动回复配置。
func (c *EWSClient) GetOofSettings(ctx context.Context, endpoint string, authType EWSAuthType, username, password, mailbox string) (OofSettings, error) {
	body := fmt.Sprintf(`<m:GetUserOofSettingsRequest><t:Mailbox><t:Address>%s</t:Address></t:Mailbox></m:GetUserOofSettingsRequest>`, xmlEscape(mailbox))
	data, err := c.doSOAP(ctx, endpoint, authType, username, password, body)
	if err != nil {
		return OofSettings{}, err
	}
	var parsed struct {
		Body struct {
			Response struct {
				ResponseMessage struct {
					ResponseClass string `xml:"ResponseClass,attr"`
					MessageText   string `xml:"MessageText"`
				} `xml:"ResponseMessage"`
				OofSettings struct {
					OofState         string `xml:"OofState"`
					ExternalAudience string `xml:"ExternalAudience"`
					Duration         struct {
						StartTime string `xml:"StartTime"`
						EndTime   string `xml:"EndTime"`
					} `xml:"Duration"`
					InternalReply struct {
						Message string `xml:"Message"`
					} `xml:"InternalReply"`
					ExternalReply struct {
						Message string `xml:"Message"`
					} `xml:"ExternalReply"`
				} `xml:"OofSettings"`
			} `xml:"GetUserOofSettingsResponse"`
		} `xml:"Body"`
	}
	if err := xml.Unmarshal(data, &parsed); err != nil {
		return OofSettings{}, fmt.Errorf("解析 EWS 外出回复设置失败：%w", err)
	}
	rm := parsed.Body.Response.ResponseMessage
	if rm.ResponseClass != "" && rm.ResponseClass != "Success" {
		return OofSettings{}, fmt.Errorf("EWS 读取外出回复失败：%s", rm.MessageText)
	}
	o := parsed.Body.Response.OofSettings
	res := OofSettings{
		State:         "disabled",
		InternalReply: stripHTMLToPlainText(o.InternalReply.Message),
		ExternalReply: stripHTMLToPlainText(o.ExternalReply.Message),
		StartTime:     parseRFC3339Millis(strings.TrimSuffix(o.Duration.StartTime, "Z") + "Z"),
		EndTime:       parseRFC3339Millis(strings.TrimSuffix(o.Duration.EndTime, "Z") + "Z"),
	}
	switch strings.ToLower(strings.TrimSpace(o.OofState)) {
	case "enabled":
		res.State = "enabled"
	case "scheduled":
		res.State = "scheduled"
	}
	switch strings.ToLower(strings.TrimSpace(o.ExternalAudience)) {
	case "all":
		res.ExternalOn, res.ExternalAll = true, true
	case "known":
		res.ExternalOn = true
	}
	return res, nil
}

// SetOofSettings 通过 EWS SetUserOofSettings 写入外出自动回复配置。
func (c *EWSClient) SetOofSettings(ctx context.Context, endpoint string, authType EWSAuthType, username, password, mailbox string, s OofSettings) error {
	state := "Disabled"
	switch s.State {
	case "enabled":
		state = "Enabled"
	case "scheduled":
		state = "Scheduled"
	}
	audience := "None"
	if s.ExternalOn {
		if s.ExternalAll {
			audience = "All"
		} else {
			audience = "Known"
		}
	}
	body := fmt.Sprintf(
		`<m:SetUserOofSettingsRequest><t:Mailbox><t:Address>%s</t:Address></t:Mailbox>`+
			`<t:UserOofSettings><t:OofState>%s</t:OofState><t:ExternalAudience>%s</t:ExternalAudience>`+
			`<t:Duration><t:StartTime>%s</t:StartTime><t:EndTime>%s</t:EndTime></t:Duration>`+
			`<t:InternalReply><t:Message>%s</t:Message></t:InternalReply>`+
			`<t:ExternalReply><t:Message>%s</t:Message></t:ExternalReply></t:UserOofSettings>`+
			`</m:SetUserOofSettingsRequest>`,
		xmlEscape(mailbox), state, audience,
		formatOofTime(s.StartTime), formatOofTime(s.EndTime),
		xmlEscape(s.InternalReply), xmlEscape(s.ExternalReply),
	)
	data, err := c.doSOAP(ctx, endpoint, authType, username, password, body)
	if err != nil {
		return err
	}
	var parsed struct {
		Body struct {
			Response struct {
				ResponseMessage struct {
					ResponseClass string `xml:"ResponseClass,attr"`
					MessageText   string `xml:"MessageText"`
				} `xml:"ResponseMessage"`
			} `xml:"SetUserOofSettingsResponse"`
		} `xml:"Body"`
	}
	if err := xml.Unmarshal(data, &parsed); err != nil {
		return fmt.Errorf("解析 EWS 保存外出回复响应失败：%w", err)
	}
	rm := parsed.Body.Response.ResponseMessage
	if rm.ResponseClass != "" && rm.ResponseClass != "Success" {
		return fmt.Errorf("EWS 保存外出回复失败：%s", rm.MessageText)
	}
	return nil
}

func easOofTime(ms int64) string {
	if ms <= 0 {
		ms = time.Now().UnixMilli()
	}
	return time.UnixMilli(ms).UTC().Format("2006-01-02T15:04:05.000Z")
}

// GetOofSettings 通过 EAS Settings(Oof Get) 读取外出自动回复配置（免 VPN 可用，需协议 12.0+）。
func (c *EASClient) GetOofSettings(
	ctx context.Context,
	endpoint, username, password, deviceID, protocolVersion, policyKey string,
	onPolicyUpdated func(string),
) (OofSettings, error) {
	reqTree := wbElem(cpSettings, "Settings",
		wbElem(cpSettings, "Oof",
			wbElem(cpSettings, "Get",
				wbText(cpSettings, "BodyType", "Text"),
			),
		),
	)
	tree, err := c.doWBXMLWithReprovision(ctx, endpoint, "Settings", username, password, deviceID, protocolVersion, policyKey, reqTree, onPolicyUpdated)
	if err != nil {
		return OofSettings{}, err
	}
	if tree == nil {
		return OofSettings{}, errors.New("EAS Settings 返回空响应")
	}
	get := tree.child("Oof").child("Get")
	if get == nil {
		return OofSettings{}, errors.New("服务器未返回外出回复设置")
	}
	res := OofSettings{State: "disabled"}
	switch strings.TrimSpace(get.childText("OofState")) {
	case "1":
		res.State = "enabled"
	case "2":
		res.State = "scheduled"
	}
	res.StartTime = parseMeetingTimeMillis(get.childText("StartTime"))
	res.EndTime = parseMeetingTimeMillis(get.childText("EndTime"))
	for _, m := range get.children("OofMessage") {
		enabled := m.childText("Enabled") == "1"
		text := strings.TrimSpace(m.childText("ReplyMessage"))
		switch {
		case m.child("AppliesToInternal") != nil:
			res.InternalReply = text
		case m.child("AppliesToExternalKnown") != nil:
			if text != "" || enabled {
				res.ExternalReply = text
			}
			if enabled {
				res.ExternalOn = true
			}
		case m.child("AppliesToExternalUnknown") != nil:
			if enabled {
				res.ExternalOn, res.ExternalAll = true, true
				if text != "" {
					res.ExternalReply = text
				}
			}
		}
	}
	return res, nil
}

// SetOofSettings 通过 EAS Settings(Oof Set) 写入外出自动回复配置。
func (c *EASClient) SetOofSettings(
	ctx context.Context,
	endpoint, username, password, deviceID, protocolVersion, policyKey string,
	s OofSettings,
	onPolicyUpdated func(string),
) error {
	state := "0"
	switch s.State {
	case "enabled":
		state = "1"
	case "scheduled":
		state = "2"
	}
	flag := func(b bool) string {
		if b {
			return "1"
		}
		return "0"
	}
	msg := func(applies string, enabled bool, text string) *wbNode {
		return wbElem(cpSettings, "OofMessage",
			wbElem(cpSettings, applies),
			wbText(cpSettings, "Enabled", flag(enabled)),
			wbText(cpSettings, "ReplyMessage", text),
			wbText(cpSettings, "BodyType", "Text"),
		)
	}
	children := []*wbNode{wbText(cpSettings, "OofState", state)}
	if state == "2" {
		children = append(children,
			wbText(cpSettings, "StartTime", easOofTime(s.StartTime)),
			wbText(cpSettings, "EndTime", easOofTime(s.EndTime)),
		)
	}
	children = append(children,
		msg("AppliesToInternal", true, s.InternalReply),
		msg("AppliesToExternalKnown", s.ExternalOn, s.ExternalReply),
		msg("AppliesToExternalUnknown", s.ExternalOn && s.ExternalAll, s.ExternalReply),
	)
	reqTree := wbElem(cpSettings, "Settings",
		wbElem(cpSettings, "Oof", wbElem(cpSettings, "Set", children...)),
	)
	tree, err := c.doWBXMLWithReprovision(ctx, endpoint, "Settings", username, password, deviceID, protocolVersion, policyKey, reqTree, onPolicyUpdated)
	if err != nil {
		return err
	}
	if tree != nil {
		if st := strings.TrimSpace(tree.childText("Status")); st != "" && st != "1" {
			return fmt.Errorf("EAS 保存外出回复失败（状态码 %s）", st)
		}
	}
	return nil
}

// GetOofSettings 读取账号在 Exchange 服务器上的外出自动回复配置（内网 EWS / 外网 EAS 双通道）。
func (s *MailService) GetOofSettings(ctx context.Context, accountID string) (OofSettings, error) {
	store, err := s.ensureStore()
	if err != nil {
		return OofSettings{}, err
	}
	acc, err := store.GetAccount(accountID)
	if err != nil {
		return OofSettings{}, err
	}
	if acc.Paused {
		return OofSettings{}, errors.New("该账号当前已暂停使用")
	}
	secret, err := s.resolveValidSecret(ctx, acc)
	if err != nil {
		return OofSettings{}, err
	}
	var res OofSettings
	switch acc.Provider {
	case ProviderExchangeEWS:
		_, err = s.runEWSDual(ctx, acc,
			func(c context.Context) error {
				var e error
				res, e = s.ewsClient.GetOofSettings(c, acc.Endpoint, EWSAuthType(acc.AuthMode), secret.Username, secret.Password, acc.Email)
				return e
			},
			func(c context.Context) error {
				es := s.ensureEASSecretReady(acc, secret)
				var e error
				res, e = s.getEASClient().GetOofSettings(c, easEndpointForAccount(acc), es.Username, es.Password, es.DeviceID, es.ProtocolVersion, es.PolicyKey, s.makeEASPolicyUpdater(acc.ID, es))
				return e
			},
		)
	case ProviderExchangeEAS:
		res, err = s.getEASClient().GetOofSettings(ctx, acc.Endpoint, secret.Username, secret.Password, secret.DeviceID, secret.ProtocolVersion, secret.PolicyKey, s.makeEASPolicyUpdater(acc.ID, secret))
	default:
		err = errors.New("当前账号协议暂不支持外出自动回复设置（仅 Exchange EWS / ActiveSync）")
	}
	return res, err
}

// SetOofSettings 保存外出自动回复配置至 Exchange 服务器（受只读保护开关约束）。
func (s *MailService) SetOofSettings(ctx context.Context, accountID string, settings OofSettings) (OofSettings, error) {
	store, err := s.ensureStore()
	if err != nil {
		return OofSettings{}, err
	}
	acc, err := store.GetAccount(accountID)
	if err != nil {
		return OofSettings{}, err
	}
	if acc.Paused {
		return OofSettings{}, errors.New("该账号当前已暂停使用")
	}
	if acc.ReadOnlyMode {
		return OofSettings{}, errors.New("该账号当前开启了「只读保护模式」，请先关闭后再修改外出自动回复")
	}
	if settings.State == "scheduled" && settings.EndTime <= settings.StartTime {
		return OofSettings{}, errors.New("计划模式下结束时间必须晚于开始时间")
	}
	secret, err := s.resolveValidSecret(ctx, acc)
	if err != nil {
		return OofSettings{}, err
	}
	switch acc.Provider {
	case ProviderExchangeEWS:
		_, err = s.runEWSDualWrite(ctx, acc,
			func(c context.Context) error {
				return s.ewsClient.SetOofSettings(c, acc.Endpoint, EWSAuthType(acc.AuthMode), secret.Username, secret.Password, acc.Email, settings)
			},
			func(c context.Context) error {
				es := s.ensureEASSecretReady(acc, secret)
				return s.getEASClient().SetOofSettings(c, easEndpointForAccount(acc), es.Username, es.Password, es.DeviceID, es.ProtocolVersion, es.PolicyKey, settings, s.makeEASPolicyUpdater(acc.ID, es))
			},
		)
	case ProviderExchangeEAS:
		err = s.getEASClient().SetOofSettings(ctx, acc.Endpoint, secret.Username, secret.Password, secret.DeviceID, secret.ProtocolVersion, secret.PolicyKey, settings, s.makeEASPolicyUpdater(acc.ID, secret))
	default:
		err = errors.New("当前账号协议暂不支持外出自动回复设置")
	}
	if err != nil {
		return OofSettings{}, err
	}
	return settings, nil
}
