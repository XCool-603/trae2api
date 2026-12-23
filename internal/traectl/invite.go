package traectl

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
)

const (
	// pathGetInviteCode 获取账号邀请码（注意：Trae CN 新版服务端可能已关闭并返回 HTTP 403）。
	pathGetInviteCode = "/trae/api/v1/pay/get_invite_code"
	// pathRedeemInviteCode 兑换邀请码（新手/好友绑定）。
	pathRedeemInviteCode = "/trae/api/v1/pay/redeem_invite_code"
	// pathActivityInfo 查询商业活动列表。
	pathActivityInfo = "/trae/api/v2/ug/activity/info"
	// pathActivityAction 参与/领取活动权益（activity_id 为字符串 ID，如 "new_user_credits"）。
	pathActivityAction = "/trae/api/v2/ug/activity/action"
	// pathCodeFissionGrant 代码分享/裂变活动发放接口（activity_id = "code_fission_202609"）。
	pathCodeFissionGrant = "/trae/api/v2/ug/code_fission/grant"
	// pathWorkFissionGrant 邀请/工作裂变活动发放接口（activity_id = "work_fission_202607"）。
	pathWorkFissionGrant = "/trae/api/v2/ug/work_fission/grant"
)

// InviteCodeInfo 邀请码信息。
type InviteCodeInfo struct {
	InviteCode    string `json:"invite_code"`
	InviteURL     string `json:"invite_url,omitempty"`
	RewardCredits int64  `json:"reward_credits,omitempty"`
	Message       string `json:"message,omitempty"`
}

// RedeemInviteResult 兑换邀请码结果。
type RedeemInviteResult struct {
	Success bool   `json:"success"`
	Credits int64  `json:"credits,omitempty"`
	Message string `json:"message"`
}

// ActivityBonusResult 单项活动福利领取结果。
type ActivityBonusResult struct {
	ActivityID   int    `json:"activity_id"`
	ActivityKey  string `json:"activity_key,omitempty"`
	ActivityName string `json:"activity_name"`
	Name         string `json:"name,omitempty"`
	Success      bool   `json:"success"`
	Credits      int64  `json:"credits,omitempty"`
	Message      string `json:"message"`
}

type commercialActivity struct {
	Enabled      bool   `json:"Enabled"`
	EnableLower  bool   `json:"enable"`
	ActivityID   string `json:"activity_id"`
	ActivityType int    `json:"activity_type"`
	WorkExtra    struct {
		AutoGrant      bool    `json:"auto_grant"`
		Eligible       bool    `json:"eligible"`
		Grantable      bool    `json:"grantable"`
		Granted        bool    `json:"granted"`
		GeneralCredits float64 `json:"general_credits"`
		WorkCredits    float64 `json:"work_credits"`
	} `json:"work_extra"`
}

func (a commercialActivity) isEnabled() bool {
	return a.Enabled || a.EnableLower
}

func (a commercialActivity) creditAmount() int64 {
	return int64(a.WorkExtra.GeneralCredits + a.WorkExtra.WorkCredits)
}

// GetInviteCode 获取当前账号的邀请码（需资格）。
func (s *Store) GetInviteCode(ctx context.Context) (*InviteCodeInfo, error) {
	if s.skipCheckin() {
		return nil, fmt.Errorf("traectl: 国际版或 SOLO 账号不支持邀请码体系")
	}

	var resp struct {
		Code    int    `json:"code"`
		Message string `json:"message"`
		Data    struct {
			InviteCode    string `json:"invite_code"`
			InviteURL     string `json:"invite_url"`
			RewardCredits int64  `json:"reward_credits"`
		} `json:"data"`
	}

	if err := s.postUGBody(ctx, pathGetInviteCode, []byte(`{}`), &resp); err != nil {
		var uge *UGError
		if errors.As(err, &uge) && uge.HTTPStatus == http.StatusForbidden {
			return nil, fmt.Errorf("traectl: Trae CN 服务端已下线或封禁旧邀请码接口 (%s HTTP 403: %s)", pathGetInviteCode, strings.TrimSpace(uge.Body))
		}
		return nil, err
	}

	if resp.Code != 0 && resp.Code != 200 {
		msg := resp.Message
		if resp.Code == 9019 {
			msg = "暂无邀请资格或活动未开启 (code=9019)"
		}
		return nil, fmt.Errorf("traectl: 获取邀请码失败 code=%d: %s", resp.Code, msg)
	}

	code := resp.Data.InviteCode
	if code == "" && resp.Data.InviteURL != "" {
		// 部分情况下邀请码在 URL query 中
		if idx := strings.Index(resp.Data.InviteURL, "code="); idx >= 0 {
			code = resp.Data.InviteURL[idx+5:]
			if am := strings.IndexByte(code, '&'); am >= 0 {
				code = code[:am]
			}
		}
	}

	return &InviteCodeInfo{
		InviteCode:    code,
		InviteURL:     resp.Data.InviteURL,
		RewardCredits: resp.Data.RewardCredits,
		Message:       resp.Message,
	}, nil
}

// RedeemInviteCode 在当前账号上兑换/绑定指定邀请码。
func (s *Store) RedeemInviteCode(ctx context.Context, inviteCode string) (*RedeemInviteResult, error) {
	if s.skipCheckin() {
		return nil, fmt.Errorf("traectl: 国际版或 SOLO 账号不支持兑换邀请码")
	}

	inviteCode = strings.TrimSpace(inviteCode)
	if inviteCode == "" {
		return nil, fmt.Errorf("traectl: 邀请码不能为空")
	}

	body, err := json.Marshal(map[string]any{
		"invite_code": inviteCode,
		"req_source":  1,
	})
	if err != nil {
		return nil, err
	}

	var resp struct {
		Code    int    `json:"code"`
		Message string `json:"message"`
		Data    struct {
			Credits int64 `json:"credits"`
		} `json:"data"`
	}

	if err := s.postUGBody(ctx, pathRedeemInviteCode, body, &resp); err != nil {
		var uge *UGError
		if errors.As(err, &uge) && uge.HTTPStatus == http.StatusForbidden {
			return nil, fmt.Errorf("traectl: Trae CN 服务端已下线或封禁旧邀请码兑换接口 (%s HTTP 403: %s)", pathRedeemInviteCode, strings.TrimSpace(uge.Body))
		}
		return nil, err
	}

	if resp.Code != 0 && resp.Code != 200 {
		msg := resp.Message
		if resp.Code == 9030 {
			msg = "邀请码无效或已过期 (code=9030)"
		} else if resp.Code == 9019 {
			msg = "当前账号不满足兑换资格（例如已非新用户）(code=9019)"
		}
		return &RedeemInviteResult{
			Success: false,
			Message: fmt.Sprintf("兑换失败 code=%d: %s", resp.Code, msg),
		}, nil
	}

	return &RedeemInviteResult{
		Success: true,
		Credits: resp.Data.Credits,
		Message: "兑换成功！已获得邀请奖励福利",
	}, nil
}

// queryCommercialActivities 查询当前账号可见的商业活动状态列表。
func (s *Store) queryCommercialActivities(ctx context.Context) ([]commercialActivity, error) {
	var resp struct {
		Code                 int                  `json:"code"`
		Message              string               `json:"message"`
		CommercialActivities []commercialActivity `json:"commercial_activities"`
		Data                 struct {
			CommercialActivities []commercialActivity `json:"commercial_activities"`
		} `json:"data"`
	}
	if err := s.postUGBody(ctx, pathActivityInfo, []byte(`{"req_source":1}`), &resp); err != nil {
		return nil, err
	}
	if resp.Code != 0 && resp.Code != 200 {
		return nil, fmt.Errorf("traectl: 查询活动列表失败 code=%d: %s", resp.Code, resp.Message)
	}
	if len(resp.CommercialActivities) > 0 {
		return resp.CommercialActivities, nil
	}
	return resp.Data.CommercialActivities, nil
}

// ClaimActivityBonus 领取指定商业活动福利。
// 注意：官方 /trae/api/v2/ug/activity/action 的 activity_id 必须传字符串标识
// （如 "new_user_credits"、"send_message_reward"），传整数 activity_type 会返回 HTTP 400。
func (s *Store) ClaimActivityBonus(ctx context.Context, activityID int, activityKey, activityName string, expectedCredits int64) (*ActivityBonusResult, error) {
	if s.skipCheckin() {
		return nil, fmt.Errorf("traectl: 国际版或 SOLO 账号不支持活动体系")
	}
	activityKey = strings.TrimSpace(activityKey)
	if activityKey == "" {
		switch activityID {
		case 102:
			activityKey = "new_user_credits"
		case 105:
			activityKey = "send_message_reward"
		case 103:
			activityKey = "code_fission_202609"
		default:
			return nil, fmt.Errorf("traectl: 缺少字符串 activity_id")
		}
	}

	targetPath := pathActivityAction
	payloadMap := map[string]any{
		"activity_id": activityKey,
		"req_source":  1,
	}
	switch activityKey {
	case "code_fission_202609":
		targetPath = pathCodeFissionGrant
		delete(payloadMap, "req_source")
	case "work_fission_202607":
		targetPath = pathWorkFissionGrant
		delete(payloadMap, "req_source")
	}
	body, err := json.Marshal(payloadMap)
	if err != nil {
		return nil, err
	}

	var resp struct {
		Code    int    `json:"code"`
		Message string `json:"message"`
		Data    struct {
			Credits int64 `json:"credits"`
		} `json:"data"`
	}

	if err := s.postUGBody(ctx, targetPath, body, &resp); err != nil {
		return nil, err
	}

	if resp.Code != 0 && resp.Code != 200 {
		return &ActivityBonusResult{
			ActivityID:   activityID,
			ActivityKey:  activityKey,
			ActivityName: activityName,
			Name:         activityName,
			Success:      false,
			Message:      fmt.Sprintf("领取失败 code=%d: %s", resp.Code, resp.Message),
		}, nil
	}

	credits := resp.Data.Credits
	if credits == 0 {
		credits = expectedCredits
	}
	return &ActivityBonusResult{
		ActivityID:   activityID,
		ActivityKey:  activityKey,
		ActivityName: activityName,
		Name:         activityName,
		Success:      true,
		Credits:      credits,
		Message:      "领取成功！",
	}, nil
}

// ClaimNewbieBonus 一键查询并领取适用的新手及商业活动积分。
func (s *Store) ClaimNewbieBonus(ctx context.Context) ([]ActivityBonusResult, error) {
	if s.skipCheckin() {
		return nil, fmt.Errorf("traectl: 国际版或 SOLO 账号不支持新手福利领取")
	}

	type activityCandidate struct {
		id      int
		key     string
		name    string
		credits int64
	}
	knownNames := map[string]string{
		"new_user_credits":        "新用户积分 (new_user_credits)",
		"send_message_reward":     "首登发消息奖励 (send_message_reward)",
		"code_fission_202609":     "代码分享裂变奖励 (code_fission_202609)",
		"work_fission_202607":     "邀请裂变奖励 (work_fission_202607)",
		"student_auth_reward_new": "学生认证奖励 (student_auth_reward_new)",
	}
	defaults := []activityCandidate{
		{id: 102, key: "new_user_credits", name: knownNames["new_user_credits"], credits: 1000},
		{id: 105, key: "send_message_reward", name: knownNames["send_message_reward"], credits: 200},
	}

	candidates := defaults
	if liveActs, err := s.queryCommercialActivities(ctx); err == nil && len(liveActs) > 0 {
		picked := make([]activityCandidate, 0, len(liveActs))
		seen := map[string]bool{}
		for _, act := range liveActs {
			if !act.isEnabled() || act.ActivityID == "" || act.ActivityID == "checkin_credits" || seen[act.ActivityID] {
				continue
			}
			// 对明确标记“已发放”或“无资格且不可领取”的活动跳过
			if act.WorkExtra.Granted {
				continue
			}
			isCoreNewbie := act.ActivityID == "new_user_credits" || act.ActivityID == "send_message_reward"
			if !act.WorkExtra.Grantable && !act.WorkExtra.Eligible {
				continue
			}
			if act.WorkExtra.AutoGrant && !act.WorkExtra.Grantable {
				continue
			}
			_ = isCoreNewbie
			label := knownNames[act.ActivityID]
			if label == "" {
				label = act.ActivityID
			}
			seen[act.ActivityID] = true
			picked = append(picked, activityCandidate{
				id:      act.ActivityType,
				key:     act.ActivityID,
				name:    label,
				credits: act.creditAmount(),
			})
		}
		if len(picked) > 0 {
			candidates = picked
		}
	}

	results := make([]ActivityBonusResult, 0, len(candidates))
	for _, act := range candidates {
		res, err := s.ClaimActivityBonus(ctx, act.id, act.key, act.name, act.credits)
		if err != nil {
			results = append(results, ActivityBonusResult{
				ActivityID:   act.id,
				ActivityKey:  act.key,
				ActivityName: act.name,
				Name:         act.name,
				Success:      false,
				Message:      err.Error(),
			})
			continue
		}
		results = append(results, *res)
	}

	return results, nil
}
