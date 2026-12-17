//go:build feishuwebhook_e2e_loopback

package main

func init() {
	allowLoopbackWebhook = true
}
