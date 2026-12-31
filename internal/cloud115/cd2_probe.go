package cloud115

import (
	"context"
	"errors"
	"strings"
	"time"

	cd2 "github.com/4Nest/moviepilot-neo-go/internal/cloud115/cd2"
)

// CD2ProbeResult 是设置页「测试连接」返回的 CD2 服务与账号摘要。
type CD2ProbeResult struct {
	SystemReady   bool   `json:"system_ready"`
	IsLogin       bool   `json:"is_login"`
	SystemUser    string `json:"system_user,omitempty"`
	CloudUserName string `json:"cloud_user_name,omitempty"`
	CloudNickName string `json:"cloud_nick_name,omitempty"`
	Root          string `json:"root"`
	Total         int64  `json:"total_space,omitempty"`
	Used          int64  `json:"used_space,omitempty"`
	Free          int64  `json:"free_space,omitempty"`
	Memberships   int    `json:"memberships"`
	MemberLevel   string `json:"member_level,omitempty"`
}

// ProbeCD2 用给定配置建立一次临时 CD2 gRPC 连接并读取系统/空间/账号信息（连接后立即关闭）。
func ProbeCD2(ctx context.Context, cfg CD2Config) (*CD2ProbeResult, error) {
	addr := strings.TrimSpace(cfg.Addr)
	if addr == "" {
		return nil, errors.New("CD2 服务地址为空")
	}
	token := strings.TrimSpace(cfg.Token)
	if token == "" {
		return nil, errors.New("CD2 API Token 为空")
	}
	root := strings.TrimSpace(cfg.Root)
	if root == "" {
		root = cd2.DefaultRoot
	}
	cli, err := cd2.New(cd2.Config{Addr: addr, Token: token, Root: root, Timeout: 15 * time.Second})
	if err != nil {
		return nil, err
	}
	defer func() { _ = cli.Close() }()

	cctx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()

	res := &CD2ProbeResult{Root: root}
	si, err := cli.SystemInfo(cctx)
	if err != nil {
		return nil, err
	}
	if si != nil {
		res.SystemReady = si.SystemReady
		res.IsLogin = si.IsLogin
		res.SystemUser = si.UserName
	}
	sp, err := cli.Space(cctx)
	if err != nil {
		return nil, err
	}
	if sp != nil {
		res.Total, res.Used, res.Free = sp.Total, sp.Used, sp.Free
	}
	acct, err := cli.Account(cctx)
	if err != nil {
		return nil, err
	}
	if acct != nil {
		res.CloudUserName = acct.CloudUserName
		res.CloudNickName = acct.CloudNickName
		res.Memberships = len(acct.Memberships)
		if len(acct.Memberships) > 0 {
			res.MemberLevel = acct.Memberships[0].Level
		}
	}
	return res, nil
}
