package upstream

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"sort"
	"strings"
	"time"
)

const (
	EpCreditDelivery = "/v1/ops/delivery"
	EpCreditClaim    = "/v1/ops/claim"
	EpCreditConfirm  = "/v1/ops/confirm"

	// CreditChannelPortal 是华为云 Portal/官方客户端当前使用的活动渠道。
	// 2026-10 实测：签到活动的 claim 请求使用 PORTAL，IDE 渠道列表可能为空。
	CreditChannelPortal = "PORTAL"
	// CreditChannelIDE 是旧版 IDE 插件使用的渠道，保留作为回退。
	CreditChannelIDE = "IDE"
)

// creditChannels 是自动签到的渠道尝试顺序。
var creditChannels = []string{CreditChannelPortal, CreditChannelIDE}

// CreditCampaignExtra 是活动时间窗；上游按 RFC3339 返回。
type CreditCampaignExtra struct {
	StartTime string `json:"startTime"`
	EndTime   string `json:"endTime"`
}

// CreditCampaign 是活动投放接口的脱敏条目；不保留 access 中的活动票据。
// Raw 保留原始条目，仅供控制台展示与排障，不参与任何业务判断。
type CreditCampaign struct {
	ID                 int                 `json:"campaignId"`
	Title              string              `json:"title"`
	Status             string              `json:"status"`
	Claimable          bool                `json:"claimable"`
	BenefitUnit        string              `json:"benefitUnit"`
	BenefitAmount      float64             `json:"benefitAmount"`
	PendingTotalAmount float64             `json:"pendingTotalAmount"`
	Extra              CreditCampaignExtra `json:"extra"`
	Channel            string              `json:"-"`
	Raw                json.RawMessage     `json:"-"`
}

type CreditClaimResult struct {
	CampaignID int     `json:"campaign_id"`
	Title      string  `json:"title"`
	OK         bool    `json:"ok"`
	Status     string  `json:"status"`
	Credits    float64 `json:"credits,omitempty"`
	Message    string  `json:"message"`
}

// CheckinResult 的 Credits 是本次领取量，不是账号余额。
type CheckinResult struct {
	OK        bool                `json:"ok"`
	Credits   float64             `json:"credits,omitempty"`
	Message   string              `json:"message"`
	Campaigns []CreditClaimResult `json:"campaigns"`
}

// NormalizeCreditChannel 归一化渠道名，空值使用 Portal。
func NormalizeCreditChannel(channel string) string {
	switch strings.ToUpper(strings.TrimSpace(channel)) {
	case "", CreditChannelPortal:
		return CreditChannelPortal
	case CreditChannelIDE:
		return CreditChannelIDE
	default:
		return strings.ToUpper(strings.TrimSpace(channel))
	}
}

func (c *Client) creditRequest(ctx context.Context, method, path string, body any, cred SignCredential) (json.RawMessage, error) {
	var raw []byte
	var err error
	if body != nil {
		raw, err = json.Marshal(body)
		if err != nil {
			return nil, err
		}
	}
	req, err := http.NewRequestWithContext(ctx, method, c.snapURL(path), bytes.NewReader(raw))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Agent-Type", "PromptCenter")
	req.Header.Set("X-Language", "zh-cn")
	signRequest(req, raw, cred)
	resp, err := c.http.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	response, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return nil, err
	}
	if resp.StatusCode >= 400 {
		return nil, &ApiError{Code: resp.StatusCode, Status: resp.StatusCode, Path: req.URL.Path, Message: truncateStr(string(response), 300)}
	}
	var envelope struct {
		Code    *int            `json:"code"`
		Message string          `json:"message"`
		Data    json.RawMessage `json:"data"`
	}
	if err := json.Unmarshal(response, &envelope); err != nil {
		return nil, fmt.Errorf("parse credit activity response: %w", err)
	}
	if envelope.Code == nil {
		return nil, fmt.Errorf("credit activity response missing business code")
	}
	if *envelope.Code != 0 {
		return nil, &ApiError{Code: *envelope.Code, Status: http.StatusBadRequest, Path: req.URL.Path, Message: envelope.Message}
	}
	return envelope.Data, nil
}

// FetchCreditCampaignsChannel 只读查询指定渠道的活动，保留每条原始条目。
// 上游在不同版本里用 items/list/records 承载数组，这里依次尝试。
func (c *Client) FetchCreditCampaignsChannel(ctx context.Context, cred SignCredential, channel string) ([]CreditCampaign, error) {
	channel = NormalizeCreditChannel(channel)
	raw, err := c.creditRequest(ctx, http.MethodGet, EpCreditDelivery+"?channel="+url.QueryEscape(channel), nil, cred)
	if err != nil {
		return nil, err
	}
	items, err := creditCampaignItems(raw)
	if err != nil {
		return nil, err
	}
	campaigns := make([]CreditCampaign, 0, len(items))
	for _, item := range items {
		var campaign CreditCampaign
		if err := json.Unmarshal(item, &campaign); err != nil {
			return nil, fmt.Errorf("parse credit campaign entry: %w", err)
		}
		campaign.Channel = channel
		campaign.Raw = append(json.RawMessage(nil), item...)
		campaigns = append(campaigns, campaign)
	}
	return campaigns, nil
}

// creditCampaignItems 从 data 中取出活动数组；缺失时报告实际收到的字段名。
func creditCampaignItems(raw json.RawMessage) ([]json.RawMessage, error) {
	var data map[string]json.RawMessage
	if err := json.Unmarshal(raw, &data); err != nil {
		return nil, fmt.Errorf("parse credit activity data: %w", err)
	}
	var seen []string
	for key := range data {
		seen = append(seen, key)
	}
	sort.Strings(seen)
	for _, key := range []string{"items", "list", "records"} {
		payload, ok := data[key]
		if !ok || len(payload) == 0 || string(payload) == "null" {
			continue
		}
		var items []json.RawMessage
		if err := json.Unmarshal(payload, &items); err != nil {
			return nil, fmt.Errorf("parse credit activity data.%s: %w", key, err)
		}
		return items, nil
	}
	return nil, fmt.Errorf("credit activity response missing data.items (got: %s)", strings.Join(seen, ","))
}

// FetchCreditCampaigns 按 Portal → IDE 顺序查询活动，返回第一个非空列表，
// 两个渠道都为空时返回空列表。全部失败才返回错误。
func (c *Client) FetchCreditCampaigns(ctx context.Context, cred SignCredential) ([]CreditCampaign, error) {
	var lastErr error
	for _, channel := range creditChannels {
		campaigns, err := c.FetchCreditCampaignsChannel(ctx, cred, channel)
		if err != nil {
			lastErr = err
			continue
		}
		if len(campaigns) > 0 {
			return campaigns, nil
		}
	}
	if lastErr != nil {
		return nil, lastErr
	}
	return nil, nil
}

// CheckinCampaigns 选出自助签到要处理的活动：单位是积分且状态可领取/待确认。
// 上游按活动实例递增发号（实测每日签到曾是 1，2026-10 变成 34），因此不能按
// ID 硬编码；标题命中签到关键词优先，若只有一个候选就按签到处理。
func CheckinCampaigns(campaigns []CreditCampaign) []CreditCampaign {
	var matched, other []CreditCampaign
	for _, campaign := range campaigns {
		if campaign.BenefitUnit != "" && !strings.EqualFold(campaign.BenefitUnit, "CREDIT") {
			continue
		}
		eligible := isClaimableStatus(campaign.Status)
		if isDailyCheckinCampaign(campaign) {
			// 签到活动无论状态如何都交给后续流程：未知状态必须被报出来，
			// 不能静默地当成「无事可做」。
			matched = append(matched, campaign)
			continue
		}
		if eligible {
			other = append(other, campaign)
		}
	}
	if len(matched) > 0 {
		return matched
	}
	// 上游换了活动号后只剩一个可领取活动时，按每日签到处理；多个则保持保守。
	if len(other) == 1 {
		return other
	}
	return nil
}

// isClaimableStatus 表示该活动在当前状态下仍可被自助领取或补确认。
func isClaimableStatus(status string) bool {
	switch strings.ToUpper(strings.TrimSpace(status)) {
	case "ELIGIBLE", "CLAIMED":
		return true
	default:
		return false
	}
}

// legacyCheckinIDs 是历史上每日签到(1)/新用户(4)的活动号。
var legacyCheckinIDs = map[int]bool{1: true, 4: true}

func isDailyCheckinCampaign(campaign CreditCampaign) bool {
	if legacyCheckinIDs[campaign.ID] {
		return true
	}
	title := strings.ToLower(campaign.Title)
	for _, keyword := range []string{"签到", "每日", "signin", "sign in", "sign-in", "checkin", "check in", "check-in", "新用户", "新手"} {
		if strings.Contains(title, keyword) {
			return true
		}
	}
	return false
}

// Checkin 领取每日签到和新用户积分。上游决定资格和每日刷新，已领取不再 claim；
// CLAIMED 只补 confirm。调用方应串行化同一账号的领取。
func (c *Client) Checkin(ctx context.Context, cred SignCredential) (CheckinResult, error) {
	campaigns, err := c.FetchCreditCampaigns(ctx, cred)
	if err != nil {
		return CheckinResult{Message: err.Error()}, err
	}
	targets := CheckinCampaigns(campaigns)
	out := CheckinResult{OK: true, Campaigns: make([]CreditClaimResult, 0, len(targets))}
	for _, campaign := range targets {
		res := c.claimCreditCampaign(ctx, cred, campaign, campaign.Channel, time.Now())
		out.Campaigns = append(out.Campaigns, res)
		out.OK = out.OK && res.OK
		out.Credits += res.Credits
	}
	parts := make([]string, 0, len(out.Campaigns))
	for _, res := range out.Campaigns {
		parts = append(parts, res.Title+": "+res.Message)
	}
	out.Message = strings.Join(parts, "; ")
	if len(parts) == 0 {
		out.Message = fmt.Sprintf("无可领取的签到或新手活动（共 %d 个活动）", len(campaigns))
	}
	return out, nil
}

// ClaimCreditCampaign 领取调用方指定的单个活动（控制台手动领取用）。
// campaign.Channel 为空时按入参渠道归一化。
func (c *Client) ClaimCreditCampaign(ctx context.Context, cred SignCredential, campaign CreditCampaign, channel string) CreditClaimResult {
	channel = NormalizeCreditChannel(channel)
	if campaign.Channel != "" {
		channel = NormalizeCreditChannel(campaign.Channel)
	}
	return c.claimCreditCampaign(ctx, cred, campaign, channel, time.Now())
}

func (c *Client) claimCreditCampaign(ctx context.Context, cred SignCredential, campaign CreditCampaign, channel string, now time.Time) CreditClaimResult {
	res := CreditClaimResult{CampaignID: campaign.ID, Title: campaign.Title, Status: strings.TrimSpace(campaign.Status), OK: true}
	if res.Title == "" {
		res.Title = fmt.Sprintf("积分活动 %d", campaign.ID)
	}
	if end, err := time.Parse(time.RFC3339Nano, campaign.Extra.EndTime); err == nil && !now.Before(end) {
		res.Message = "活动已结束"
		return res
	}
	if start, err := time.Parse(time.RFC3339Nano, campaign.Extra.StartTime); err == nil && now.Before(start) {
		res.Message = "活动尚未开始"
		return res
	}
	switch strings.ToUpper(res.Status) {
	case "CONFIRMED", "CONSUMED":
		res.Message = "已领取"
		return res
	case "CLAIMED":
		// 已到账但尚未确认；不得重复领取。
	case "ELIGIBLE":
		if !campaign.Claimable {
			res.OK, res.Message = false, "暂不可领取，稍后重试"
			return res
		}
		key, err := creditIdempotentKey()
		if err != nil {
			res.OK, res.Message = false, "生成请求标识失败: "+err.Error()
			return res
		}
		if _, err := c.creditRequest(ctx, http.MethodPost, EpCreditClaim, map[string]any{
			"campaignId": campaign.ID, "channel": channel, "idempotentKey": key,
		}, cred); err != nil {
			res.OK, res.Message = false, err.Error()
			return res
		}
		res.Status = "CLAIMED"
		res.Credits = campaign.PendingTotalAmount
		if res.Credits <= 0 {
			res.Credits = campaign.BenefitAmount
		}
	case "":
		res.Message = "未获得活动资格"
		return res
	default:
		res.OK, res.Message = false, "未知活动状态: "+res.Status
		return res
	}
	if _, err := c.creditRequest(ctx, http.MethodPost, EpCreditConfirm, map[string]any{
		"campaignId": campaign.ID, "channel": channel,
	}, cred); err != nil {
		res.OK, res.Message = false, "已领取，确认失败，稍后重试: "+err.Error()
		return res
	}
	res.Status = "CONFIRMED"
	res.Message = "已补确认"
	if res.Credits > 0 {
		res.Message = fmt.Sprintf("领取成功（%g 积分）", res.Credits)
	}
	return res
}

// creditIdempotentKey 生成与官方客户端一致的 32 位小写十六进制请求标识。
func creditIdempotentKey() (string, error) {
	var buf [16]byte
	if _, err := rand.Read(buf[:]); err != nil {
		return "", err
	}
	return hex.EncodeToString(buf[:]), nil
}
