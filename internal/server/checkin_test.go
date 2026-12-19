package server

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"codearts2api/internal/auth"
	"codearts2api/internal/pool"
	"codearts2api/internal/upstream"
)

type adminCheckinClient struct{ calls int }

func (c *adminCheckinClient) Checkin(context.Context, upstream.SignCredential) (upstream.CheckinResult, error) {
	c.calls++
	return upstream.CheckinResult{OK: true, Credits: 1000, Message: "领取成功（1000 积分）"}, nil
}

// adminCreditCampaignClient 同时实现 Checkin 与活动列表/单活动领取能力。
type adminCreditCampaignClient struct {
	campaigns []upstream.CreditCampaign
	listed    []string
	claimed   []string
	err       error
}

func (c *adminCreditCampaignClient) Checkin(context.Context, upstream.SignCredential) (upstream.CheckinResult, error) {
	return upstream.CheckinResult{OK: true}, nil
}

func (c *adminCreditCampaignClient) FetchCreditCampaignsChannel(_ context.Context, _ upstream.SignCredential, channel string) ([]upstream.CreditCampaign, error) {
	c.listed = append(c.listed, channel)
	if c.err != nil {
		return nil, c.err
	}
	out := make([]upstream.CreditCampaign, len(c.campaigns))
	copy(out, c.campaigns)
	for i := range out {
		out[i].Channel = channel
	}
	return out, nil
}

func (c *adminCreditCampaignClient) ClaimCreditCampaign(_ context.Context, _ upstream.SignCredential, campaign upstream.CreditCampaign, channel string) upstream.CreditClaimResult {
	c.claimed = append(c.claimed, fmt.Sprintf("%d@%s", campaign.ID, channel))
	return upstream.CreditClaimResult{CampaignID: campaign.ID, Title: campaign.Title, OK: true, Status: "CONFIRMED", Credits: 100, Message: "领取成功（100 积分）"}
}

func newCheckinHandler(t *testing.T, client pool.CheckinClient) *Handler {
	t.Helper()
	a := auth.New("u1", "user", "domain", "token", "ak", "sk", time.Now().Add(2*time.Hour).Format(time.RFC3339), "", "")
	p, err := pool.New([]*auth.Auth{a}, pool.Config{CheckinClient: client}, "")
	if err != nil {
		t.Fatal(err)
	}
	return NewHandler(Config{Pool: p, APIKey: "test-key"})
}

// 签到配置页读取的是上游真实活动清单：不按硬编码 ID 过滤，活动编号原样返回。
func TestAdminCheckinCampaignsListsUpstreamEntries(t *testing.T) {
	client := &adminCreditCampaignClient{campaigns: []upstream.CreditCampaign{
		{ID: 34, Title: "每日签到", Status: "ELIGIBLE", Claimable: true, BenefitUnit: "CREDIT", BenefitAmount: 100, PendingTotalAmount: 100, Raw: json.RawMessage(`{"campaignId":34}`)},
		{ID: 35, Title: "学生认证", Status: "ELIGIBLE", Claimable: false, BenefitUnit: "CREDIT"},
	}}
	h := newCheckinHandler(t, client)
	for _, tc := range []struct {
		name, body, key string
		status          int
	}{
		{name: "unauthorized", body: `{"uid":"u1"}`, status: http.StatusUnauthorized},
		{name: "missing uid", body: `{}`, key: "test-key", status: http.StatusBadRequest},
		{name: "unknown account", body: `{"uid":"nope"}`, key: "test-key", status: http.StatusNotFound},
		{name: "ok", body: `{"uid":"u1"}`, key: "test-key", status: http.StatusOK},
	} {
		t.Run(tc.name, func(t *testing.T) {
			req := httptest.NewRequest(http.MethodPost, "/admin/api/checkin/campaigns", strings.NewReader(tc.body))
			req.Header.Set("Authorization", "Bearer "+tc.key)
			rec := httptest.NewRecorder()
			h.ServeHTTP(rec, req)
			if rec.Code != tc.status {
				t.Fatalf("status=%d body=%s", rec.Code, rec.Body.String())
			}
			if rec.Code != http.StatusOK {
				return
			}
			var response struct {
				OK        bool                 `json:"ok"`
				Channel   string               `json:"channel"`
				Campaigns []creditCampaignView `json:"campaigns"`
			}
			if err := json.Unmarshal(rec.Body.Bytes(), &response); err != nil {
				t.Fatal(err)
			}
			if !response.OK || response.Channel != upstream.CreditChannelPortal || len(response.Campaigns) != 2 {
				t.Fatalf("unexpected response: %s", rec.Body.String())
			}
			if response.Campaigns[0].CampaignID != 34 || response.Campaigns[0].Title != "每日签到" || !response.Campaigns[0].Claimable {
				t.Fatalf("campaign not preserved: %+v", response.Campaigns[0])
			}
			if len(response.Campaigns[0].Raw) == 0 {
				t.Fatalf("raw entry missing: %s", rec.Body.String())
			}
		})
	}
	if len(client.listed) == 0 || client.listed[0] != upstream.CreditChannelPortal {
		t.Fatalf("listed channels=%v", client.listed)
	}
}

// 手动领取使用调用方给出的活动编号与渠道，不依赖本地白名单。
func TestAdminCheckinClaimUsesRequestedCampaign(t *testing.T) {
	client := &adminCreditCampaignClient{campaigns: []upstream.CreditCampaign{
		{ID: 34, Title: "每日签到", Status: "ELIGIBLE", Claimable: true, BenefitUnit: "CREDIT", BenefitAmount: 100},
	}}
	h := newCheckinHandler(t, client)
	for _, tc := range []struct {
		name, body, key string
		status          int
		wantCalls       int
	}{
		{name: "missing campaign", body: `{"uid":"u1"}`, key: "test-key", status: http.StatusBadRequest},
		{name: "unknown campaign", body: `{"uid":"u1","campaign_id":99}`, key: "test-key", status: http.StatusOK},
		{name: "ok", body: `{"uid":"u1","campaign_id":34,"channel":"PORTAL"}`, key: "test-key", status: http.StatusOK, wantCalls: 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			before := len(client.claimed)
			req := httptest.NewRequest(http.MethodPost, "/admin/api/checkin/claim", strings.NewReader(tc.body))
			req.Header.Set("Authorization", "Bearer "+tc.key)
			rec := httptest.NewRecorder()
			h.ServeHTTP(rec, req)
			if rec.Code != tc.status {
				t.Fatalf("status=%d body=%s", rec.Code, rec.Body.String())
			}
			if got := len(client.claimed) - before; got != tc.wantCalls {
				t.Fatalf("claims=%d want=%d body=%s", got, tc.wantCalls, rec.Body.String())
			}
		})
	}
	if len(client.claimed) != 1 || client.claimed[0] != "34@PORTAL" {
		t.Fatalf("claimed=%v", client.claimed)
	}
}

// 只实现 Checkin 的注入客户端没有活动列表能力，必须明确报错而不是静默空列表。
func TestAdminCheckinCampaignsRejectsLimitedClient(t *testing.T) {
	h := newCheckinHandler(t, &adminCheckinClient{})
	req := httptest.NewRequest(http.MethodPost, "/admin/api/checkin/campaigns", strings.NewReader(`{"uid":"u1"}`))
	req.Header.Set("Authorization", "Bearer test-key")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"ok":false`) {
		t.Fatalf("status=%d body=%s", rec.Code, rec.Body.String())
	}
}

func TestAdminCheckinClaimsInsteadOfKeepalive(t *testing.T) {
	c := &adminCheckinClient{}
	a := auth.New("u1", "user", "domain", "token", "ak", "sk", time.Now().Add(2*time.Hour).Format(time.RFC3339), "", "")
	p, err := pool.New([]*auth.Auth{a}, pool.Config{CheckinClient: c}, "")
	if err != nil {
		t.Fatal(err)
	}
	h := NewHandler(Config{Pool: p, APIKey: "test-key"})
	for _, tc := range []struct {
		body, key     string
		status, calls int
	}{
		{`{}`, "", http.StatusUnauthorized, 0},
		{`{"uid":"missing"}`, "test-key", http.StatusNotFound, 0},
		{`{"uid":"u1"}`, "test-key", http.StatusOK, 1},
		{`{}`, "test-key", http.StatusOK, 2},
	} {
		req := httptest.NewRequest(http.MethodPost, "/admin/api/checkin", strings.NewReader(tc.body))
		req.Header.Set("Authorization", "Bearer "+tc.key)
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		if rec.Code != tc.status || c.calls != tc.calls {
			t.Fatalf("status=%d calls=%d body=%s", rec.Code, c.calls, rec.Body.String())
		}
		if rec.Code == http.StatusOK {
			var response struct {
				OK      bool           `json:"ok"`
				Results []actionResult `json:"results"`
			}
			if err := json.Unmarshal(rec.Body.Bytes(), &response); err != nil || !response.OK || len(response.Results) != 1 || response.Results[0].Credits != 1000 {
				t.Fatalf("invalid claim response: %s", rec.Body.String())
			}
		}
	}
}
