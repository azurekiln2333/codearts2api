package pool

import (
	"context"
	"errors"
	"fmt"
	"time"

	"codearts2api/internal/upstream"
)

// CheckinClient 允许注入独立的活动客户端；默认使用各账号的上游客户端。
type CheckinClient interface {
	Checkin(context.Context, upstream.SignCredential) (upstream.CheckinResult, error)
}

// CreditCampaignClient 是可选能力：按渠道读取活动列表、领取指定活动。
// 控制台的签到配置页用它做只读探查与手动领取；只实现 Checkin 的注入客户端
// 仍可正常工作，只是不提供这些能力。
type CreditCampaignClient interface {
	FetchCreditCampaignsChannel(context.Context, upstream.SignCredential, string) ([]upstream.CreditCampaign, error)
	ClaimCreditCampaign(context.Context, upstream.SignCredential, upstream.CreditCampaign, string) upstream.CreditClaimResult
}

type CheckinStatus struct {
	OK        bool      `json:"ok"`
	Message   string    `json:"message"`
	CheckedAt time.Time `json:"checked_at"`
}

// creditCredential 校验（必要时刷新）账号凭证并返回签名凭据。
// 活动故障只影响签到结果，不改动账号健康状态。
func (p *Pool) creditCredential(ctx context.Context, a *Account) (upstream.SignCredential, error) {
	ok, err := p.ValidateContext(ctx, a)
	if err != nil || !ok {
		if err == nil {
			err = fmt.Errorf("token invalid; re-login required")
		}
		return upstream.SignCredential{}, err
	}
	authz := a.AuthSnapshot()
	if authz == nil {
		return upstream.SignCredential{}, fmt.Errorf("account credentials unavailable")
	}
	token, ak, sk := authz.Credentials()
	return upstream.SignCredential{SecurityToken: token, AccessKeyID: ak, SecretAccessKey: sk}, nil
}

// creditCampaignClient 取支持活动列表/单活动领取的客户端。
func (p *Pool) creditCampaignClient(a *Account) (CreditCampaignClient, error) {
	if p.cfg.CheckinClient != nil {
		client, ok := p.cfg.CheckinClient.(CreditCampaignClient)
		if !ok {
			return nil, errors.New("injected checkin client does not expose credit campaigns")
		}
		return client, nil
	}
	client, ok := any(a.Client).(CreditCampaignClient)
	if !ok {
		return nil, errors.New("upstream client does not expose credit campaigns")
	}
	return client, nil
}

// creditAccountLocked 取账号并加签到互斥锁；返回解锁函数。
func (p *Pool) creditAccountLocked(name string) (*Account, func(), error) {
	a := p.Get(name)
	if a == nil {
		return nil, func() {}, fmt.Errorf("account not found")
	}
	a.checkinMu.Lock()
	unlock := func() { a.checkinMu.Unlock() }
	a.mu.Lock()
	disabled := a.disabled
	a.mu.Unlock()
	if disabled {
		unlock()
		return nil, func() {}, fmt.Errorf("account disabled")
	}
	return a, unlock, nil
}

// CreditCampaigns 只读读取指定账号在给定渠道下的活动列表。
// channel 为空时使用 Portal；不领取、不修改签到状态。
func (p *Pool) CreditCampaigns(ctx context.Context, name, channel string) ([]upstream.CreditCampaign, error) {
	a, unlock, err := p.creditAccountLocked(name)
	if err != nil {
		return nil, err
	}
	defer unlock()
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	cred, err := p.creditCredential(ctx, a)
	if err != nil {
		return nil, err
	}
	client, err := p.creditCampaignClient(a)
	if err != nil {
		return nil, err
	}
	return client.FetchCreditCampaignsChannel(ctx, cred, channel)
}

// ClaimCampaign 领取指定账号的单个活动。先按同一渠道读取活动列表定位条目，
// 再执行 claim → confirm；结果同时记录为该账号的签到状态。
func (p *Pool) ClaimCampaign(ctx context.Context, name string, campaignID int, channel string) (upstream.CheckinResult, error) {
	a, unlock, err := p.creditAccountLocked(name)
	if err != nil {
		return upstream.CheckinResult{}, err
	}
	defer unlock()
	if err := ctx.Err(); err != nil {
		return upstream.CheckinResult{}, err
	}
	cred, err := p.creditCredential(ctx, a)
	if err != nil {
		return upstream.CheckinResult{}, err
	}
	client, err := p.creditCampaignClient(a)
	if err != nil {
		return upstream.CheckinResult{}, err
	}
	campaigns, err := client.FetchCreditCampaignsChannel(ctx, cred, channel)
	if err != nil {
		return upstream.CheckinResult{}, err
	}
	var target *upstream.CreditCampaign
	for i := range campaigns {
		if campaigns[i].ID == campaignID {
			target = &campaigns[i]
			break
		}
	}
	if target == nil {
		return upstream.CheckinResult{}, fmt.Errorf("campaign %d not found in channel %s", campaignID, upstream.NormalizeCreditChannel(channel))
	}
	res := client.ClaimCreditCampaign(ctx, cred, *target, channel)
	out := upstream.CheckinResult{OK: res.OK, Credits: res.Credits, Message: res.Title + ": " + res.Message, Campaigns: []upstream.CreditClaimResult{res}}
	a.mu.Lock()
	a.checkin = &CheckinStatus{OK: out.OK, Message: out.Message, CheckedAt: time.Now()}
	a.mu.Unlock()
	return out, nil
}

// Checkin 串行领取指定账号的每日签到和新手福利。活动故障只记录签到结果，
// 不计入推理错误、冷却或禁用；token 仍由原有 Validate/RefreshToken 处理。
func (p *Pool) Checkin(ctx context.Context, name string) (upstream.CheckinResult, error) {
	a, unlock, err := p.creditAccountLocked(name)
	if err != nil {
		return upstream.CheckinResult{}, err
	}
	defer unlock()
	if err := ctx.Err(); err != nil {
		return upstream.CheckinResult{}, err
	}
	cred, err := p.creditCredential(ctx, a)
	if err != nil {
		return upstream.CheckinResult{}, err
	}
	client := p.cfg.CheckinClient
	if client == nil {
		client = a.Client
	}
	result, err := client.Checkin(ctx, cred)
	if err != nil {
		result.OK, result.Message = false, err.Error()
	}
	a.mu.Lock()
	a.checkin = &CheckinStatus{OK: result.OK, Message: result.Message, CheckedAt: time.Now()}
	a.mu.Unlock()
	return result, err
}
