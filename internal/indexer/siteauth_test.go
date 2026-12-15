package indexer

import (
	"context"
	"strings"
	"testing"
)

func TestSiteAuthRejectsForeignOrCorruptedEncryptedParams(t *testing.T) {
	ctx := context.Background()
	reg, err := NewBundleRegistry("")
	if err != nil {
		t.Fatalf("加载内嵌 sites bundle 失败: %v", err)
	}

	foreignMgr := NewSiteAuthManager(SiteAuthOptions{
		Registry:  reg,
		SecretKey: "foreign-machine-secret-key-000001",
	})
	foreignCipher, err := foreignMgr.EncryptParamValue("foreign-real-passkey")
	if err != nil || !strings.HasPrefix(foreignCipher, encParamPrefix) {
		t.Fatalf("生成异机密文失败: cipher=%q err=%v", foreignCipher, err)
	}

	store := newMemConfigStore()
	verifierCalled := 0
	localMgr := NewSiteAuthManager(SiteAuthOptions{
		Registry:  reg,
		Store:     store,
		SecretKey: "local-instance-secret-key-999999",
		Verifier: func(_ context.Context, _ string, _ AuthSiteSpec, params map[string]string) (AuthDiagCode, string) {
			verifierCalled++
			if params["passkey"] == "local-valid-passkey" {
				return DiagOK, "verified"
			}
			return DiagInvalidCredentials, "bad passkey"
		},
	})

	// 1. EncryptParamValue 直接拒绝异机 SECRET_KEY 加密的 enc:v1: 密文与损坏密文
	if _, err := localMgr.EncryptParamValue(foreignCipher); err == nil || !strings.Contains(err.Error(), "无法被当前实例密钥解密") {
		t.Fatalf("EncryptParamValue 应拒绝异机密文，实际 err=%v", err)
	}
	if _, err := localMgr.EncryptParamValue("enc:v1:not-valid-base64!!!"); err == nil || !strings.Contains(err.Error(), "无法被当前实例密钥解密") {
		t.Fatalf("EncryptParamValue 应拒绝损坏密文，实际 err=%v", err)
	}

	// 2. saveStoredParams 遇到异机密文拒绝落库
	err = localMgr.saveStoredParams(ctx, UserSiteAuthParams{
		Site:   "audiences",
		Params: FlexStringMap{"uid": "1001", "passkey": foreignCipher},
	})
	if err == nil || !strings.Contains(err.Error(), "无法被当前实例密钥解密") {
		t.Fatalf("saveStoredParams 应拒绝异机密文，实际 err=%v", err)
	}
	if _, ok, _ := store.GetConfig(ctx, SystemConfigKeyUserSiteAuthParams); ok {
		t.Fatal("异机密文被拒绝时不应写入 SystemConfigStore")
	}

	// 3. Authenticate 主站或备用站包含异机 enc:v1: 密文时直接拦截、不触发远端校验且不落库
	res1 := localMgr.Authenticate(ctx, UserSiteAuthParams{
		Site:   "audiences",
		Params: FlexStringMap{"uid": "1001", "passkey": foreignCipher},
	})
	if res1.Success || !strings.Contains(res1.Message, "无法被当前实例密钥解密") {
		t.Fatalf("Authenticate 应拒绝主站异机密文，实际=%+v", res1)
	}
	if verifierCalled != 0 {
		t.Fatalf("异机密文应在远端请求前拦截，verifierCalled=%d", verifierCalled)
	}

	res2 := localMgr.Authenticate(ctx, UserSiteAuthParams{
		Site:         "audiences",
		Params:       FlexStringMap{"uid": "1001", "passkey": "local-valid-passkey"},
		BackupSite:   "mteam",
		BackupParams: FlexStringMap{"apikey": foreignCipher},
	})
	if res2.Success || !strings.Contains(res2.Message, "无法被当前实例密钥解密") {
		t.Fatalf("Authenticate 应拒绝备用站异机密文，实际=%+v", res2)
	}
	if _, ok, _ := store.GetConfig(ctx, SystemConfigKeyUserSiteAuthParams); ok {
		t.Fatal("备用站含异机密文时不应写入任何配置")
	}

	// 4. 当前实例自身密钥加密的合法 enc:v1: 密文可通过校验并正常认证落库
	localCipher, err := localMgr.EncryptParamValue("local-valid-passkey")
	if err != nil {
		t.Fatalf("本机加密失败: %v", err)
	}
	sameOut, err := localMgr.EncryptParamValue(localCipher)
	if err != nil || sameOut != localCipher {
		t.Fatalf("本机合法密文应原样通过校验: out=%q err=%v", sameOut, err)
	}
	res3 := localMgr.Authenticate(ctx, UserSiteAuthParams{
		Site:   "audiences",
		Params: FlexStringMap{"uid": "1001", "passkey": localCipher},
	})
	if !res3.Success || res3.AuthLevel != 2 {
		t.Fatalf("本机合法密文重提应可正常解密认证成功，实际=%+v", res3)
	}
	loaded, err := localMgr.loadStoredParams(ctx)
	if err != nil || loaded == nil || loaded.Params["passkey"] != "local-valid-passkey" {
		t.Fatalf("落库后解密还原应为明文 local-valid-passkey，实际 loaded=%+v err=%v", loaded, err)
	}
}
