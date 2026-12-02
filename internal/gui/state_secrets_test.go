package gui

import (
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/yetone/magpie/internal/settings"
)

// /api/state's settings, polled after nearly every click, carry none of
// the credentials /api/settings keeps on disk: a saved proxy's password,
// inline proxy credentials, the old LAN key, notification credentials,
// the GitHub token, and observability and update hook credentials.
// The same applies to the last state served at start (?last=1).
func TestStateSendsNoCredentials(t *testing.T) {
	sandboxHome(t)
	const pass, lan, bark, gh = "hunter2-proxy-pass", "sk-magpie-statelanstatelanstatelan0123", "bark-state-key-0123", "ghp_statetokenstatetoken0123"
	const tg, dc = "7123:state-telegram-token", "https://discord.com/api/webhooks/1/state-discord-hook"
	const poToken, poUser = "aStatePushoverTokenForTests001", "uStatePushoverUserKeyForTest01"
	const otelToken = "state-otlp-header-token"
	const hookURL, hookToken = "http://watchtower/state-webhook-secret", "state-webhook-token"
	const ding, dingSec, sck = "https://oapi.dingtalk.com/robot/send?access_token=stateDingTalkToken0123", "SECstateDingTalkSecret0123", "SCT1TstateServerChanKey0123"
	h := Handler(nil, nil)
	call := func(method, path, body string) string {
		t.Helper()
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, httptest.NewRequest(method, path, strings.NewReader(body)))
		if rec.Code != 200 {
			t.Fatalf("%s %d %s", path, rec.Code, rec.Body)
		}
		return rec.Body.String()
	}
	call("POST", "/api/proxies/save", `{"name":"Office","url":"http://10.0.0.1:8080","user":"me","pass":"`+pass+`"}`)
	s := settings.Load()
	if len(s.Proxies) != 1 || s.Proxies[0].Pass != pass {
		t.Fatalf("the proxy wasn't saved: %+v", s.Proxies)
	}
	s.LANKey, s.BarkKey, s.GitHubToken = lan, bark, gh
	s.Proxy = "http://inline-primary:fixture-primary@127.0.0.1:18801"
	s.PluginProxy = "direct"
	s.PluginProxyCustom = "socks5://inline-plugin:fixture-plugin@127.0.0.1:18802"
	s.UpdateProxy = "https://inline-update:fixture-update@127.0.0.1:18803"
	s.TelegramToken, s.TelegramChat, s.DiscordWebhook = tg, "12345", dc
	s.PushoverToken, s.PushoverUser = poToken, poUser
	s.DingTalkWebhook, s.DingTalkSecret, s.ServerChanKey = ding, dingSec, sck
	s.OTel.Headers = map[string]string{"Authorization": "Bearer " + otelToken}
	s.UpdateHook, s.UpdateHookToken = hookURL, hookToken
	if err := settings.Save(s); err != nil {
		t.Fatal(err)
	}
	saved := settings.Load()
	for _, path := range []string{"/api/state", "/api/state?last=1"} {
		body := call("GET", path, "")
		if path == "/api/state?last=1" && body == "null\n" {
			t.Fatal("no state was kept for the next start")
		}
		for _, secret := range []string{pass, lan, bark, gh, tg, dc, "state-discord-hook", "fixture-primary", "fixture-plugin", "fixture-update", poToken, poUser, otelToken, "state-webhook-secret", hookToken, "stateDingTalkToken0123", dingSec, sck} {
			if strings.Contains(body, secret) {
				t.Errorf("%s carries %q", path, secret)
			}
		}
	}
	after := settings.Load()
	if len(after.Proxies) != 1 || after.Proxies[0].Pass != pass || after.LANKey != lan || after.BarkKey != bark || after.GitHubToken != gh || after.TelegramToken != tg || after.DiscordWebhook != dc || after.PushoverToken != poToken || after.PushoverUser != poUser ||
		after.DingTalkWebhook != ding || after.DingTalkSecret != dingSec || after.ServerChanKey != sck {
		t.Fatal("the credentials on disk were changed")
	}
	if after.Proxy != saved.Proxy || after.ProxyCustom != saved.ProxyCustom ||
		after.PluginProxy != saved.PluginProxy || after.PluginProxyCustom != saved.PluginProxyCustom ||
		after.UpdateProxy != saved.UpdateProxy || after.UpdateProxyCustom != saved.UpdateProxyCustom {
		t.Fatal("the inline proxies on disk were changed")
	}
	if after.OTel.Headers["Authorization"] != "Bearer "+otelToken {
		t.Fatal("the observability credential on disk was changed")
	}
	if after.UpdateHook != hookURL || after.UpdateHookToken != hookToken {
		t.Fatal("the webhook settings on disk were changed")
	}
}
