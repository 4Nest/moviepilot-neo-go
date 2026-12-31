package cloud115

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
)

type cookieSpaceSize struct {
	Size       flexInt64 `json:"size"`
	SizeFormat string    `json:"size_format"`
}

type cookieSpaceInfo struct {
	AllTotal  cookieSpaceSize `json:"all_total"`
	AllRemain cookieSpaceSize `json:"all_remain"`
	AllUse    cookieSpaceSize `json:"all_use"`
}

// accountInfoViaCookie 通过 115 Cookie WebAPI /user/info 读取账号与实时空间信息。
func (c *Client) accountInfoViaCookie(ctx context.Context) (*AccountInfo, error) {
	ck, ok := c.pickCookieHealthy()
	if !ok {
		return nil, ErrChannelUnavailable
	}
	base := strings.TrimRight(strings.TrimSpace(c.cfg.WebAPIBaseURL), "/")
	if base == "" {
		base = DefaultWebAPIBaseURL
	}
	raw, err := c.doCookieAPIRequest(ctx, ck, http.MethodGet, base+"/user/info", "", nil, "")
	if err != nil {
		return nil, err
	}
	var env struct {
		State   flexBool        `json:"state"`
		Errno   flexInt64       `json:"errno"`
		ErrNo   flexInt64       `json:"errNo"`
		Code    flexInt64       `json:"code"`
		Error   string          `json:"error"`
		Message string          `json:"message"`
		Msg     string          `json:"msg"`
		Data    json.RawMessage `json:"data"`
	}
	if err := json.Unmarshal(raw, &env); err != nil {
		return nil, err
	}
	if !bool(env.State) {
		errno := env.Errno
		if errno == 0 {
			errno = env.ErrNo
		}
		if errno == 0 {
			errno = env.Code
		}
		if errno == 99 && ck.App != "" && ck.App != AppWeb {
			return c.verifyCookieViaCheckSSO(ctx, ck.App, ck.Cookie)
		}
		return nil, errors.New("115 Cookie 账号信息查询失败: " + firstNonEmptyTip(env.Error, env.Message, env.Msg, "登录超时或凭证已失效"))
	}
	var data struct {
		UserID    flexString `json:"user_id"`
		UserName  string     `json:"user_name"`
		Name      string     `json:"name"`
		Face      string     `json:"face"`
		UserFaceS string     `json:"user_face_s"`
		UserFaceM string     `json:"user_face_m"`
		UserFaceL string     `json:"user_face_l"`
		VIPName   string     `json:"vip_name"`
		VIP       flexInt64  `json:"vip"`
		VIPInfo   struct {
			LevelName string    `json:"level_name"`
			Expire    flexInt64 `json:"expire"`
		} `json:"vip_info"`
		RTSpaceInfo cookieSpaceInfo `json:"rt_space_info"`
		SpaceInfo   cookieSpaceInfo `json:"space_info"`
	}
	// 真实 115 webapi /user/info 的 data 可能是 JSON 字符串（二次编码），也兼容直接对象；
	// 非 web 端 Cookie（如 tv）只返回手机号字符串，空间信息需另取 /files/index_info?aid=1。
	phoneName := ""
	payload := bytes.TrimSpace(env.Data)
	if len(payload) > 0 && payload[0] == '"' {
		var wrapped string
		if jerr := json.Unmarshal(payload, &wrapped); jerr == nil {
			if trimmed := strings.TrimSpace(wrapped); strings.HasPrefix(trimmed, "{") {
				payload = []byte(trimmed)
			} else {
				phoneName = trimmed
				payload = nil
			}
		}
	}
	if len(payload) > 0 {
		_ = unmarshalObjectOrEmpty(payload, &data)
	}
	space := data.RTSpaceInfo
	if space.AllTotal.Size == 0 && space.AllRemain.Size == 0 && space.AllUse.Size == 0 {
		space = data.SpaceInfo
	}
	if space.AllTotal.Size == 0 && space.AllRemain.Size == 0 && space.AllUse.Size == 0 {
		if idxRaw, ierr := c.doCookieAPIRequest(ctx, ck, http.MethodGet, base+"/files/index_info?aid=1", "", nil, ""); ierr == nil {
			var idxEnv struct {
				State flexBool        `json:"state"`
				Error string          `json:"error"`
				Data  json.RawMessage `json:"data"`
			}
			if json.Unmarshal(idxRaw, &idxEnv) == nil && bool(idxEnv.State) {
				var idxData struct {
					SpaceInfo cookieSpaceInfo `json:"space_info"`
				}
				idxPayload := bytes.TrimSpace(idxEnv.Data)
				if len(idxPayload) > 0 && idxPayload[0] == '"' {
					var wrapped string
					if jerr := json.Unmarshal(idxPayload, &wrapped); jerr == nil {
						idxPayload = []byte(wrapped)
					}
				}
				if unmarshalObjectOrEmpty(idxPayload, &idxData) == nil {
					space = idxData.SpaceInfo
				}
			}
		}
	}
	userID := strings.TrimSpace(data.UserID.String())
	if userID == "" {
		userID = extractUserIDFromCookieUID(extractCookieUID(ck.Cookie))
	}
	vipLevel := firstNonEmptyTip(data.VIPInfo.LevelName, data.VIPName)
	if vipLevel == "" && data.VIP > 0 {
		vipLevel = "VIP"
	}
	total := int64(space.AllTotal.Size)
	avail := int64(space.AllRemain.Size)
	used := int64(space.AllUse.Size)
	if used <= 0 && total > avail {
		used = total - avail
	}
	return &AccountInfo{
		UserID:       userID,
		UserName:     firstNonEmptyTip(data.UserName, data.Name, phoneName),
		Avatar:       firstNonEmptyTip(data.UserFaceM, data.Face, data.UserFaceS, data.UserFaceL),
		VIPLevel:     vipLevel,
		VIPExpire:    int64(data.VIPInfo.Expire),
		Total:        total,
		Available:    avail,
		Used:         used,
		TotalFormat:  strings.TrimSpace(space.AllTotal.SizeFormat),
		UsedFormat:   strings.TrimSpace(space.AllUse.SizeFormat),
		RemainFormat: strings.TrimSpace(space.AllRemain.SizeFormat),
	}, nil
}
