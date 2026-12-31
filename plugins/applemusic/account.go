package applemusic

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/liuran001/MusicBot-Go/bot/platform"
)

func (a *AppleMusicPlatform) SupportedLoginMethods() []string {
	return []string{"cookie"}
}

// ShowLanguage implements platform.LanguageProvider: report the account
// storefront, current language, and the languages that storefront supports
// (fetched live — the supported set varies per storefront).
func (a *AppleMusicPlatform) ShowLanguage(ctx context.Context) (string, error) {
	if a == nil || a.client == nil {
		return "Apple Music 插件未初始化", nil
	}
	info, err := a.client.fetchStorefrontInfo(ctx, a.client.userToken(ctx))
	if err != nil {
		return fmt.Sprintf("🍎 Apple Music 语言\n- 当前 Storefront: %s\n- 当前语言: %s\n- 获取支持语言失败: %v",
			a.client.CurrentStorefront(), a.client.CurrentLanguage(), err), nil
	}
	var b strings.Builder
	fmt.Fprintf(&b, "🍎 Apple Music 语言\n")
	fmt.Fprintf(&b, "- 账号 Storefront: %s（%s）\n", info.ID, info.Name)
	fmt.Fprintf(&b, "- 当前语言: %s\n", a.client.CurrentLanguage())
	fmt.Fprintf(&b, "- 账号默认语言: %s\n", info.DefaultLang)
	fmt.Fprintf(&b, "- 支持的语言:\n")
	for _, lang := range info.SupportedLangs {
		marker := "  •"
		if strings.EqualFold(lang, a.client.CurrentLanguage()) {
			marker = "  ✅"
		}
		fmt.Fprintf(&b, "%s %s\n", marker, lang)
	}
	fmt.Fprintf(&b, "\n用 /login applemusic lang <语言> 设置，例如 /login applemusic lang %s", info.DefaultLang)
	return b.String(), nil
}

// SetLanguage implements platform.LanguageProvider: validate the language
// against the storefront's supported set, apply it, and persist to config.
func (a *AppleMusicPlatform) SetLanguage(ctx context.Context, lang string) (string, error) {
	if a == nil || a.client == nil {
		return "Apple Music 插件未初始化", nil
	}
	if err := a.client.SetLanguage(ctx, lang); err != nil {
		return fmt.Sprintf("❌ 设置失败：%v", err), nil
	}
	return fmt.Sprintf("✅ Apple Music 语言已设为 %s 并写回配置。", a.client.CurrentLanguage()), nil
}

func (a *AppleMusicPlatform) AccountStatus(ctx context.Context) (platform.AccountStatus, error) {
	status := platform.AccountStatus{
		Platform:        a.Name(),
		DisplayName:     a.Metadata().DisplayName,
		AuthMode:        "cookie",
		CanCheckCookie:  true,
		CanRenewCookie:  false,
		SupportedLogins: a.SupportedLoginMethods(),
	}
	if a == nil || a.client == nil {
		status.Summary = "- 状态: 插件未初始化"
		return status, nil
	}

	token := a.client.MediaUserToken()
	if strings.TrimSpace(token) == "" {
		status.Summary = "- 状态: 未配置 media-user-token\n- Storefront: " + a.client.CurrentStorefront() + "\n- Language: " + a.client.CurrentLanguage()
		return status, nil
	}

	lines := []string{"- 状态: 已配置 media-user-token"}
	lines = append(lines, "- Token: "+maskTokenValue(token))
	lines = append(lines, "- Storefront: "+a.client.CurrentStorefront())
	lines = append(lines, "- Language: "+a.client.CurrentLanguage())

	probeCtx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	info, err := a.client.fetchStorefrontInfo(probeCtx, token)
	if err == nil {
		status.LoggedIn = true
	}
	lines = append(lines, "- 验证: "+tokenCheckText(info, err))

	status.Summary = strings.Join(lines, "\n")
	return status, nil
}

func (a *AppleMusicPlatform) ImportCookie(ctx context.Context, raw string) (platform.CookieImportResult, error) {
	if a == nil || a.client == nil {
		return platform.CookieImportResult{}, fmt.Errorf("applemusic client unavailable")
	}

	token := normalizeMediaUserToken(raw)
	if token == "" {
		return platform.CookieImportResult{}, fmt.Errorf("没有找到 media-user-token，请提供令牌、包含它的 Cookie，或带 musicToken 的 JSON 会话备份")
	}

	// Catalog searches succeed even with an invalid token, so ask the account.
	verifyCtx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	info, err := a.client.fetchStorefrontInfo(verifyCtx, token)
	if errors.Is(err, platform.ErrAuthRequired) {
		return platform.CookieImportResult{}, fmt.Errorf("media-user-token 无效或已过期，原有登录未改动")
	}
	if err := a.client.persistToken(token); err != nil {
		return platform.CookieImportResult{}, err
	}
	a.client.SetMediaUserToken(token)
	if info != nil {
		a.client.applyStorefront(token, info)
	}
	return platform.CookieImportResult{
		Updated: true,
		Message: "Apple Music media-user-token 已更新\n" + tokenCheckText(info, err),
	}, nil
}

func (a *AppleMusicPlatform) CheckCookie(ctx context.Context) (platform.CookieCheckResult, error) {
	if a == nil || a.client == nil {
		return platform.CookieCheckResult{OK: false, Message: "Apple Music 插件未初始化"}, nil
	}

	token := a.client.MediaUserToken()
	if strings.TrimSpace(token) == "" {
		return platform.CookieCheckResult{OK: false, Message: "未配置 media-user-token"}, nil
	}

	checkCtx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	info, err := a.client.fetchStorefrontInfo(checkCtx, token)
	return platform.CookieCheckResult{OK: err == nil, Message: "Apple Music " + tokenCheckText(info, err)}, nil
}

func tokenCheckText(info *storefrontInfo, err error) string {
	switch {
	case err == nil:
		return fmt.Sprintf("Token 有效（账号地区: %s）", strings.ToUpper(info.ID))
	case errors.Is(err, platform.ErrAuthRequired):
		return "Token 无效或已过期"
	default:
		return fmt.Sprintf("暂时无法验证 Token（%v）", err)
	}
}

// Client helpers for account management

func (c *Client) MediaUserToken() string {
	if c == nil {
		return ""
	}
	c.accountMu.RLock()
	defer c.accountMu.RUnlock()
	return c.mediaUserToken
}

// userToken returns the token for catalog and account requests.
func (c *Client) userToken(context.Context) string {
	return c.MediaUserToken()
}

func (c *Client) SetMediaUserToken(token string) {
	if c == nil {
		return
	}
	token = normalizeMediaUserToken(token)
	c.accountMu.Lock()
	defer c.accountMu.Unlock()
	c.mediaUserToken = token
}

func (c *Client) persistToken(token string) error {
	if c == nil {
		return fmt.Errorf("applemusic client unavailable")
	}
	if c.persistFunc == nil {
		return fmt.Errorf("applemusic persist func unavailable")
	}
	return c.persistFunc(map[string]string{"media_user_token": normalizeMediaUserToken(token)})
}

// normalizeMediaUserToken extracts the token from what an admin may paste: the
// token itself, a Cookie string that contains it, or a JSON session backup. Only
// the music token is taken from a backup; its FairPlay state belongs to the
// exporting device.
func normalizeMediaUserToken(raw string) string {
	raw = strings.TrimSpace(strings.Trim(strings.TrimSpace(raw), "`\"'"))
	if strings.HasPrefix(raw, "{") {
		var session struct {
			MusicToken string `json:"musicToken"`
		}
		if json.Unmarshal([]byte(raw), &session) != nil {
			return ""
		}
		return strings.TrimSpace(session.MusicToken)
	}
	if len(raw) >= 7 && strings.EqualFold(raw[:7], "cookie:") {
		raw = strings.TrimSpace(raw[7:])
	}
	for part := range strings.SplitSeq(raw, ";") {
		name, value, found := strings.Cut(part, "=")
		if found && strings.EqualFold(strings.TrimSpace(name), "media-user-token") {
			return strings.Trim(strings.TrimSpace(value), `"`)
		}
	}
	if strings.ContainsAny(raw, "; \t\r\n") {
		return ""
	}
	return raw
}

func maskTokenValue(value string) string {
	value = strings.TrimSpace(value)
	if value == "" {
		return ""
	}
	if len(value) <= 8 {
		return strings.Repeat("*", len(value))
	}
	return value[:4] + strings.Repeat("*", len(value)-8) + value[len(value)-4:]
}
