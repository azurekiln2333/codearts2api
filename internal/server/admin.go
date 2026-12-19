package server

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	"codearts2api/internal/audit"
	"codearts2api/internal/auth"
	"codearts2api/internal/upstream"
)

// adminOverview reads cached runtime diagnostics only; it never starts model
// discovery, benefit claims or real inference probes.
func (h *Handler) adminOverview(w http.ResponseWriter, r *http.Request) {
	total, healthy, disabled, cooling, _ := h.cfg.Pool.Stats()
	quota := h.cfg.Pool.QuotaSnapshot()
	models := h.modelList()
	ids := make([]map[string]any, 0, len(models))
	for _, m := range models {
		ids = append(ids, map[string]any{"id": m["id"]})
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"service": "codearts2api",
		"region":  "cn",
		"stats": map[string]any{
			"total":    total,
			"healthy":  healthy,
			"disabled": disabled,
			"cooling":  cooling,
			"credits":  quota.Remaining,
		},
		"quota":    quota,
		"accounts": h.cfg.Pool.List(),
		"models":   ids,
		"schedule": map[string]any{
			"watch": h.cfg.WatchInfo,
		},
		// Actual effective runtime limits (no provenance subsystem).
		"effective": h.effectiveLimits(),
		// Explicit build identity: known:false rather than a guessed commit.
		"build": h.buildInfo(),
		"audit": h.auditStats(),
	})
}

// effectiveLimits reports the values actually in force, so an operator can
// verify a deployment without reading config files.
func (h *Handler) effectiveLimits() map[string]any {
	maxConcurrent := map[string]int{}
	for _, st := range h.cfg.Pool.List() {
		name, _ := st["name"].(string)
		if v, ok := st["max_concurrent"].(int); ok && name != "" {
			maxConcurrent[name] = v
		}
	}
	pc := h.cfg.Pool.Config()
	return map[string]any{
		"startup_timeout":       h.cfg.StartupTimeout.String(),
		"account_wait_timeout":  h.cfg.AccountWaitTimeout.String(),
		"upstream_idle_timeout": pc.UpstreamTimeout.String(),
		"stream_write_timeout":  h.cfg.StreamWriteTimeout.String(),
		"max_rotate":            h.cfg.MaxRotate,
		"max_pending":           pc.MaxPending,
		"queue_max_attempts":    h.cfg.QueueMaxAttempts,
		"queue_retry_delay":     h.cfg.QueueRetryDelay.String(),
		"default_model":         h.cfg.DefaultModel,
		"max_concurrent":        maxConcurrent,
	}
}

// buildInfo exposes an explicit known/unknown build identity.
func (h *Handler) buildInfo() map[string]any {
	commit := BuildCommit
	known := commit != ""
	out := map[string]any{"commit": commit, "known": known}
	if known {
		out["commit"] = truncateMsg(commit, 64)
	}
	if BuildTime != "" {
		out["built_at"] = truncateMsg(BuildTime, 40)
	} else {
		out["built_at"] = nil
	}
	return out
}

func (h *Handler) auditStats() any {
	if h.cfg.Audit == nil {
		return map[string]any{"enabled": false}
	}
	return h.cfg.Audit.Stats()
}

// adminRequests serves the bounded recent audit window. Older retained files are
// the on-disk archive and are intentionally not served here.
func (h *Handler) adminRequests(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	group := q.Get("outcome_group")
	if group != "" && group != "success" && group != "failure" {
		writeOpenAIError(w, http.StatusBadRequest, "invalid_request", "outcome_group must be success or failure")
		return
	}
	if h.cfg.Audit == nil {
		page := h.cfg.Audit.Snapshot(audit.Query{})
		writeJSON(w, http.StatusOK, map[string]any{
			"events": []any{}, "disabled": true, "window": 0, "archive": "disabled",
			"usage": page.Usage,
		})
		return
	}
	query := audit.Query{
		Limit:        atoiDefault(q.Get("limit"), 50),
		Outcome:      q.Get("outcome"),
		OutcomeGroup: group,
		Account:      q.Get("account"),
		Model:        q.Get("model"),
		Status:       atoiDefault(q.Get("status"), 0),
	}
	if before := q.Get("before"); before != "" {
		if n, err := strconv.ParseUint(before, 10, 64); err == nil {
			query.Before = n
		}
	}
	if since := q.Get("since"); since != "" {
		if ts, err := time.Parse(time.RFC3339, since); err == nil {
			query.Since = ts
		}
	}
	page := h.cfg.Audit.Snapshot(query)
	writeJSON(w, http.StatusOK, map[string]any{
		"events":         page.Events,
		"next_before":    page.NextBefore,
		"has_more":       page.HasMore,
		"dropped":        page.Dropped,
		"write_failures": page.WriteFailed,
		"window":         page.Window,
		"disabled":       page.Disabled,
		"archive":        "older retained files are on-disk only",
		"usage":          page.Usage,
	})
}

// adminAudit exposes sink counters, effective retention limits and observed usage
// over the bounded recent window, without scanning the on-disk archive.
func (h *Handler) adminAudit(w http.ResponseWriter, r *http.Request) {
	page := h.cfg.Audit.Snapshot(audit.Query{Limit: 1})
	writeJSON(w, http.StatusOK, map[string]any{"audit": h.auditStats(), "usage": page.Usage})
}

func atoiDefault(s string, fallback int) int {
	if s == "" {
		return fallback
	}
	n, err := strconv.Atoi(s)
	if err != nil {
		return fallback
	}
	return n
}

type uidBody struct {
	UID     string `json:"uid"`
	Account string `json:"account"`
	Reason  string `json:"reason"`
}

func readUIDBody(r *http.Request) (uidBody, error) {
	var b uidBody
	defer r.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(r.Body, 1<<20))
	if err != nil {
		return b, err
	}
	if len(strings.TrimSpace(string(raw))) == 0 {
		return b, nil
	}
	if err := json.Unmarshal(raw, &b); err != nil {
		return b, err
	}
	if b.UID == "" {
		b.UID = b.Account
	}
	return b, nil
}

// readJSONBody 把请求体解码到任意目标；空体视为零值。
func readJSONBody(r *http.Request, target any) error {
	defer r.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(r.Body, 1<<20))
	if err != nil {
		return err
	}
	if len(strings.TrimSpace(string(raw))) == 0 {
		return nil
	}
	return json.Unmarshal(raw, target)
}

type actionResult struct {
	UID     string  `json:"uid"`
	OK      bool    `json:"ok"`
	Credits float64 `json:"credits,omitempty"`
	Message string  `json:"message,omitempty"`
}

// adminCredits 保留旧路由，校验/刷新登录态；不把它当作真实积分查询。
func (h *Handler) adminCredits(w http.ResponseWriter, r *http.Request) {
	body, err := readUIDBody(r)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"ok": false, "message": "bad json: " + err.Error()})
		return
	}
	targets := h.pickTargets(body.UID)
	results := make([]actionResult, 0, len(targets))
	var mu sync.Mutex
	var wg sync.WaitGroup
	sem := make(chan struct{}, 5)
	for _, uid := range targets {
		uid := uid
		wg.Add(1)
		go func() {
			defer wg.Done()
			sem <- struct{}{}
			defer func() { <-sem }()
			acct := h.cfg.Pool.Get(uid)
			res := actionResult{UID: uid}
			if acct == nil {
				res.Message = "no account"
			} else if ok, err := h.cfg.Pool.Validate(acct); err != nil {
				res.Message = err.Error()
			} else if !ok {
				res.Message = "token invalid"
			} else {
				res.OK = true
				res.Message = "ok"
			}
			mu.Lock()
			results = append(results, res)
			mu.Unlock()
		}()
	}
	wg.Wait()
	writeJSON(w, http.StatusOK, map[string]any{
		"ok": allOK(results), "message": summaryMsg("刷新状态", results), "results": results,
	})
}

// adminCheckin 领取指定账号或全部启用账号的签到/新手活动积分。
func (h *Handler) adminCheckin(w http.ResponseWriter, r *http.Request) {
	body, err := readUIDBody(r)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"ok": false, "message": "bad json: " + err.Error()})
		return
	}
	if body.UID != "" && h.cfg.Pool.Get(body.UID) == nil {
		writeJSON(w, http.StatusNotFound, map[string]any{"ok": false, "message": "account not found"})
		return
	}
	results := make([]actionResult, 0)
	for _, uid := range h.pickTargets(body.UID) {
		ctx, cancel := context.WithTimeout(r.Context(), time.Minute)
		result, err := h.cfg.Pool.Checkin(ctx, uid)
		cancel()
		res := actionResult{UID: uid, OK: result.OK, Credits: result.Credits, Message: result.Message}
		if err != nil {
			res.OK, res.Message = false, err.Error()
		}
		results = append(results, res)
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"ok": allOK(results), "message": summaryMsg("签到/新手领取", results), "results": results,
	})
}

// creditCampaignView 是签到配置页展示的活动条目；raw 保留上游原始条目便于排障。
type creditCampaignView struct {
	CampaignID    int             `json:"campaign_id"`
	Title         string          `json:"title"`
	Status        string          `json:"status"`
	Claimable     bool            `json:"claimable"`
	BenefitUnit   string          `json:"benefit_unit,omitempty"`
	BenefitAmount float64         `json:"benefit_amount,omitempty"`
	PendingAmount float64         `json:"pending_amount,omitempty"`
	StartTime     string          `json:"start_time,omitempty"`
	EndTime       string          `json:"end_time,omitempty"`
	Raw           json.RawMessage `json:"raw,omitempty"`
}

// adminCheckinCampaigns 只读列出某账号在指定渠道下的活动投放清单。
// 不改动账号健康、签到状态或积分，供控制台核对上游活动编号与状态。
func (h *Handler) adminCheckinCampaigns(w http.ResponseWriter, r *http.Request) {
	var body struct {
		uidBody
		Channel string `json:"channel"`
	}
	if err := readJSONBody(r, &body); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"ok": false, "message": "bad json: " + err.Error()})
		return
	}
	uid := body.UID
	if uid == "" {
		uid = body.Account
	}
	if uid == "" {
		writeJSON(w, http.StatusBadRequest, map[string]any{"ok": false, "message": "uid 必填：此页按单个账号读取活动列表"})
		return
	}
	if h.cfg.Pool.Get(uid) == nil {
		writeJSON(w, http.StatusNotFound, map[string]any{"ok": false, "message": "account not found"})
		return
	}
	channel := upstream.NormalizeCreditChannel(body.Channel)
	ctx, cancel := context.WithTimeout(r.Context(), time.Minute)
	campaigns, err := h.cfg.Pool.CreditCampaigns(ctx, uid, channel)
	cancel()
	if err != nil {
		writeJSON(w, http.StatusOK, map[string]any{"ok": false, "uid": uid, "channel": channel, "message": err.Error(), "campaigns": []creditCampaignView{}})
		return
	}
	views := make([]creditCampaignView, 0, len(campaigns))
	for _, campaign := range campaigns {
		views = append(views, creditCampaignView{
			CampaignID:    campaign.ID,
			Title:         campaign.Title,
			Status:        campaign.Status,
			Claimable:     campaign.Claimable,
			BenefitUnit:   campaign.BenefitUnit,
			BenefitAmount: campaign.BenefitAmount,
			PendingAmount: campaign.PendingTotalAmount,
			StartTime:     campaign.Extra.StartTime,
			EndTime:       campaign.Extra.EndTime,
			Raw:           campaign.Raw,
		})
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"ok": true, "uid": uid, "channel": channel, "campaigns": views,
		"message": fmt.Sprintf("渠道 %s 返回 %d 个活动", channel, len(views)),
	})
}

// adminCheckinClaim 手动领取指定活动；渠道与活动编号都来自活动列表本身。
func (h *Handler) adminCheckinClaim(w http.ResponseWriter, r *http.Request) {
	var body struct {
		uidBody
		Channel    string `json:"channel"`
		CampaignID int    `json:"campaign_id"`
	}
	if err := readJSONBody(r, &body); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"ok": false, "message": "bad json: " + err.Error()})
		return
	}
	uid := body.UID
	if uid == "" {
		uid = body.Account
	}
	if uid == "" || body.CampaignID <= 0 {
		writeJSON(w, http.StatusBadRequest, map[string]any{"ok": false, "message": "uid 与 campaign_id 必填"})
		return
	}
	if h.cfg.Pool.Get(uid) == nil {
		writeJSON(w, http.StatusNotFound, map[string]any{"ok": false, "message": "account not found"})
		return
	}
	channel := upstream.NormalizeCreditChannel(body.Channel)
	ctx, cancel := context.WithTimeout(r.Context(), time.Minute)
	result, err := h.cfg.Pool.ClaimCampaign(ctx, uid, body.CampaignID, channel)
	cancel()
	if err != nil {
		writeJSON(w, http.StatusOK, map[string]any{"ok": false, "uid": uid, "channel": channel, "campaign_id": body.CampaignID, "message": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"ok": result.OK, "uid": uid, "channel": channel, "campaign_id": body.CampaignID,
		"credits": result.Credits, "message": result.Message,
	})
}

// adminKeepalive 刷新即将过期的 token。
func (h *Handler) adminKeepalive(w http.ResponseWriter, r *http.Request) {
	body, err := readUIDBody(r)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"ok": false, "message": "bad json: " + err.Error()})
		return
	}
	targets := h.pickTargets(body.UID)
	results := make([]actionResult, 0, len(targets))
	for _, uid := range targets {
		acct := h.cfg.Pool.Get(uid)
		res := actionResult{UID: uid}
		if acct == nil {
			res.Message = "no account"
			results = append(results, res)
			continue
		}
		// Validate 内部会在临近过期时自动 Refresh
		ok, verr := h.cfg.Pool.Validate(acct)
		if verr != nil {
			res.Message = verr.Error()
		} else if !ok {
			res.Message = "token invalid"
		} else {
			res.OK = true
			res.Message = "refreshed/validated"
		}
		results = append(results, res)
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"ok": allOK(results), "message": summaryMsg("保活", results), "results": results,
	})
}

func (h *Handler) adminReload(w http.ResponseWriter, r *http.Request) {
	if h.cfg.AuthDir == "" {
		writeJSON(w, http.StatusBadRequest, map[string]any{"ok": false, "message": "auth_dir 未配置"})
		return
	}
	auths, err := auth.LoadDir(h.cfg.AuthDir)
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]any{"ok": false, "message": err.Error()})
		return
	}
	h.cfg.Pool.SyncToDir(auths)
	total, healthy, _, _, _ := h.cfg.Pool.Stats()
	writeJSON(w, http.StatusOK, map[string]any{
		"ok": true, "message": "已重载 auths", "loaded": len(auths), "total": total, "healthy": healthy,
	})
}

func (h *Handler) adminEnable(w http.ResponseWriter, r *http.Request) {
	body, err := readUIDBody(r)
	if err != nil || body.UID == "" {
		writeJSON(w, http.StatusBadRequest, map[string]any{"ok": false, "message": "uid required"})
		return
	}
	if !h.cfg.Pool.Enable(body.UID) {
		writeJSON(w, http.StatusNotFound, map[string]any{"ok": false, "message": "account not found"})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "message": "已启用 " + body.UID})
}

func (h *Handler) adminDisable(w http.ResponseWriter, r *http.Request) {
	body, err := readUIDBody(r)
	if err != nil || body.UID == "" {
		writeJSON(w, http.StatusBadRequest, map[string]any{"ok": false, "message": "uid required"})
		return
	}
	reason := body.Reason
	if reason == "" {
		reason = "manual disable"
	}
	h.cfg.Pool.Disable(body.UID, reason)
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "message": "已禁用 " + body.UID})
}

func (h *Handler) adminClearCooldown(w http.ResponseWriter, r *http.Request) {
	body, err := readUIDBody(r)
	if err != nil || body.UID == "" {
		writeJSON(w, http.StatusBadRequest, map[string]any{"ok": false, "message": "uid required"})
		return
	}
	if !h.cfg.Pool.ClearCooldown(body.UID) {
		writeJSON(w, http.StatusNotFound, map[string]any{"ok": false, "message": "account not found"})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "message": "已清冷却 " + body.UID})
}

func (h *Handler) pickTargets(uid string) []string {
	if uid != "" {
		if h.cfg.Pool.Get(uid) == nil {
			return nil
		}
		return []string{uid}
	}
	out := make([]string, 0)
	for _, st := range h.cfg.Pool.List() {
		if disabled, _ := st["disabled"].(bool); disabled {
			continue
		}
		if u, ok := st["uid"].(string); ok && u != "" {
			out = append(out, u)
		}
	}
	return out
}

func allOK(results []actionResult) bool {
	if len(results) == 0 {
		return true
	}
	for _, r := range results {
		if !r.OK {
			return false
		}
	}
	return true
}

func summaryMsg(action string, results []actionResult) string {
	if len(results) == 0 {
		return action + ": 无目标账号"
	}
	ok, fail := 0, 0
	for _, r := range results {
		if r.OK {
			ok++
		} else {
			fail++
		}
	}
	if fail == 0 {
		return action + "完成: " + itoa(ok) + " 成功"
	}
	return action + "完成: " + itoa(ok) + " 成功 / " + itoa(fail) + " 失败"
}

func itoa(n int) string {
	if n == 0 {
		return "0"
	}
	var b [12]byte
	i := len(b)
	for n > 0 {
		i--
		b[i] = byte('0' + n%10)
		n /= 10
	}
	return string(b[i:])
}
