package cloud115

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"strconv"
	"strings"
)

// cookieWriteForm 调用 115 网页版 Cookie WebAPI 的写操作端点。
func (c *Client) cookieWriteForm(ctx context.Context, ck *CookieCredential, endpoint string, form url.Values) error {
	base := strings.TrimRight(strings.TrimSpace(c.cfg.WebAPIBaseURL), "/")
	if base == "" {
		base = DefaultWebAPIBaseURL
	}
	raw, err := c.doCookieAPIRequest(ctx, ck, http.MethodPost, base+endpoint, "application/x-www-form-urlencoded", []byte(form.Encode()), "")
	if err != nil {
		return err
	}
	var r struct {
		State   flexBool  `json:"state"`
		ErrNo   flexInt64 `json:"errNo"`
		Errno   flexInt64 `json:"errno"`
		Code    flexInt64 `json:"code"`
		Error   string    `json:"error"`
		Message string    `json:"message"`
	}
	if err := json.Unmarshal(raw, &r); err != nil {
		return fmt.Errorf("115 Cookie %s 响应非 JSON: %w", endpoint, err)
	}
	if bool(r.State) {
		c.RecordCookieAuthSuccess()
		return nil
	}
	code := int64(r.ErrNo)
	if code == 0 {
		code = int64(r.Errno)
	}
	if code == 0 {
		code = int64(r.Code)
	}
	msg := firstNonEmptyTip(r.Error, r.Message, "115 Cookie 写操作失败")
	codeStr := strconv.FormatInt(code, 10)
	c.note115Risk911(ctx, codeStr, msg)
	if isCookieAuthExpiredCode(codeStr, msg) {
		c.RecordCookieAuthExpired(ctx, codeStr, msg)
		return fmt.Errorf("%w (code=%d msg=%s)", ErrCookieAuthExpired, code, msg)
	}
	if isCookieRateLimitCode(codeStr, msg) {
		c.qos.CoolChannel("cookie:"+ck.ID, c.maxGuardCooldown())
		return fmt.Errorf("%w (code=%d msg=%s)", ErrCloudGuardTripped, code, msg)
	}
	return fmt.Errorf("115 Cookie %s 失败 (code=%d): %s", endpoint, code, msg)
}

func (c *Client) renameViaCookie(ctx context.Context, fileID, newName string) error {
	ck, ok := c.pickCookieHealthy()
	if !ok {
		return c.cookieChannelUnavailableErr()
	}
	form := url.Values{}
	form.Set("files_new_name["+fileID+"]", newName)
	return c.cookieWriteForm(ctx, ck, "/files/batch_rename", form)
}

func (c *Client) moveIDsViaCookie(ctx context.Context, ids []string, destCID string) ([]string, error) {
	ck, ok := c.pickCookieHealthy()
	if !ok {
		return nil, c.cookieChannelUnavailableErr()
	}
	var moved []string
	for start := 0; start < len(ids); start += cloud115BatchOpChunkSize {
		end := start + cloud115BatchOpChunkSize
		if end > len(ids) {
			end = len(ids)
		}
		chunk := ids[start:end]
		form := url.Values{}
		for i, id := range chunk {
			form.Set(fmt.Sprintf("fid[%d]", i), id)
		}
		form.Set("pid", destCID)
		if err := c.cookieWriteForm(ctx, ck, "/files/move", form); err != nil {
			return moved, err
		}
		moved = append(moved, chunk...)
	}
	return moved, nil
}

func (c *Client) deleteIDsViaCookie(ctx context.Context, ids []string) ([]string, error) {
	ck, ok := c.pickCookieHealthy()
	if !ok {
		return nil, c.cookieChannelUnavailableErr()
	}
	var deleted []string
	for start := 0; start < len(ids); start += cloud115BatchOpChunkSize {
		end := start + cloud115BatchOpChunkSize
		if end > len(ids) {
			end = len(ids)
		}
		chunk := ids[start:end]
		form := url.Values{}
		for i, id := range chunk {
			form.Set(fmt.Sprintf("fid[%d]", i), id)
		}
		form.Set("ignore_warn", "1")
		if err := c.cookieWriteForm(ctx, ck, "/rb/delete", form); err != nil {
			return deleted, err
		}
		deleted = append(deleted, chunk...)
	}
	return deleted, nil
}
