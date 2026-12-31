package soda

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/liuran001/MusicBot-Go/bot/platform"
	"github.com/liuran001/MusicBot-Go/bot/util"
)

func (s *SodaPlatform) SupportedLoginMethods() []string {
	return []string{"qr", "cookie", "status"}
}

func (s *SodaPlatform) AccountStatus(ctx context.Context) (platform.AccountStatus, error) {
	status := platform.AccountStatus{
		Platform:        s.Name(),
		DisplayName:     s.Metadata().DisplayName,
		AuthMode:        "cookie",
		CanCheckCookie:  true,
		CanRenewCookie:  false,
		SupportedLogins: s.SupportedLoginMethods(),
	}
	if s == nil || s.client == nil {
		status.Summary = "- 状态: 插件未初始化"
		return status, nil
	}
	jar := sodaCookiePairs(s.client.Cookie())
	if jar.session() == "" {
		status.Summary = "- 状态: 未登录"
		if len(jar) > 0 {
			status.Summary = "- 状态: 仅配置辅助 Cookie，未检测到 sessionid"
		}
		return status, nil
	}
	fields := "- Cookie 字段: " + strings.Join(jar.names(), ", ")
	probeCtx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	profile, err := s.client.refreshProfile(probeCtx)
	switch {
	case err == nil:
		status.LoggedIn = true
		status.UserID = profile.UserID
		status.Nickname = profile.Nickname
		status.Summary = strings.Join([]string{
			"- 状态: 已登录",
			"- 昵称: " + profile.Nickname,
			"- UID: " + maskSodaValue(profile.UserID),
			"- 会员: " + util.FirstNonEmpty(profile.VIP, "无"),
			fields,
		}, "\n")
	case sodaLoginRejected(err):
		status.Summary = "- 状态: 登录已失效，请重新登录\n" + fields
	default:
		status.Summary = "- 状态: 暂时无法确认登录（" + err.Error() + "）\n" + fields
		if s.client.loginExpired() {
			status.Summary = "- 状态: 登录已失效，请重新登录\n" + fields
		}
	}
	return status, nil
}

// ImportCookie checks the login before it replaces the current one. A login
// exported together with its device keeps using that device.
func (s *SodaPlatform) ImportCookie(ctx context.Context, raw string) (platform.CookieImportResult, error) {
	if s == nil || s.client == nil {
		return platform.CookieImportResult{}, fmt.Errorf("soda client unavailable")
	}
	jar := parseSodaCookie(raw)
	if len(jar) == 0 {
		return platform.CookieImportResult{}, fmt.Errorf("cookie empty")
	}
	profile, err := s.client.login(ctx, jar, parseSodaDevice(raw))
	if profile == nil {
		if sodaLoginRejected(err) {
			return platform.CookieImportResult{}, fmt.Errorf("汽水音乐没有接受这份 Cookie，请重新获取: %w", err)
		}
		return platform.CookieImportResult{}, err
	}
	message := "汽水音乐登录成功：" + describeSodaProfile(profile)
	if err != nil {
		message += "\n" + err.Error()
	}
	return platform.CookieImportResult{Updated: true, Message: message}, nil
}

// Cookie returns the cookie header of the login, usable or not.
func (c *Client) Cookie() string {
	if c == nil {
		return ""
	}
	c.account.mu.Lock()
	defer c.account.mu.Unlock()
	return strings.TrimSpace(c.cookie)
}

func maskSodaValue(value string) string {
	value = strings.TrimSpace(value)
	if len(value) <= 4 {
		return strings.Repeat("*", len(value))
	}
	return value[:2] + strings.Repeat("*", len(value)-4) + value[len(value)-2:]
}
