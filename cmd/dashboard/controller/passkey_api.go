package controller

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/gin-gonic/gin"
	"github.com/gin-gonic/gin/binding"
	"golang.org/x/crypto/bcrypt"

	"github.com/railzen/nezha-zero/model"
	"github.com/railzen/nezha-zero/pkg/audit"
	"github.com/railzen/nezha-zero/pkg/mygin"
	"github.com/railzen/nezha-zero/pkg/utils"
	"github.com/railzen/nezha-zero/service/singleton"
)

// passkey 管理通行密钥（仅超管）。通行密钥只能在设置页添加：
//   - verify-options：为当前会话的敏感操作临时授权签发通行密钥验证选项
//   - grant：用通行密钥代替动态验证码，为当前会话授予敏感操作授权
//   - register-options：校验二次验证（已启用时）后签发注册选项
//   - register：保存注册结果
//   - delete：校验二次验证后删除，并注销其他会话
func (ma *memberAPI) passkey(c *gin.Context) {
	c.Request.Body = http.MaxBytesReader(c.Writer, c.Request.Body, 2*passkeyMaxPayloadBytes)
	var req struct {
		Operation  string          `json:"operation"`
		Name       string          `json:"name"`
		ID         uint64          `json:"id"`
		Code       string          `json:"code"`
		Passkey    string          `json:"passkey"`
		Password   string          `json:"password"`
		Credential json.RawMessage `json:"credential"`
	}
	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(http.StatusOK, model.Response{Code: http.StatusBadRequest, Message: "请求错误"})
		return
	}
	binding, ok := passkeySessionBinding(c)
	if !ok {
		c.JSON(http.StatusOK, model.Response{Code: http.StatusForbidden, Message: "当前登录会话不支持通行密钥"})
		return
	}
	user := c.MustGet(model.CtxKeyAuthorizedUser).(*model.User)

	switch strings.TrimSpace(req.Operation) {
	case "verify-options":
		if !singleton.PasskeyEnabled() {
			c.JSON(http.StatusOK, model.Response{Code: http.StatusBadRequest, Message: "未添加通行密钥"})
			return
		}
		assertion, err := beginPasskeyAssertion(c, passkeyPurposeSessionVerify, binding)
		if err != nil {
			c.JSON(http.StatusOK, model.Response{Code: http.StatusBadRequest, Message: err.Error()})
			return
		}
		c.JSON(http.StatusOK, model.Response{Code: http.StatusOK, Result: assertion})

	case "grant":
		ma.passkeyGrant(c, req.Passkey)

	case "register-options":
		// 仅 OAuth 登录且未开启双重验证时没有可校验的因素，被盗会话可无声植入通行密钥，须先开启双重验证
		if !singleton.Conf.PasswordLoginActive() && !singleton.Conf.TwoFactorActive() {
			c.JSON(http.StatusOK, model.Response{Code: http.StatusForbidden, Message: "仅使用 OAuth 登录时，需先开启双重验证才能添加通行密钥"})
			return
		}
		name, message := normalizePasskeyName(req.Name)
		if message != "" {
			c.JSON(http.StatusOK, model.Response{Code: http.StatusBadRequest, Message: message})
			return
		}
		// 通行密钥可直接登录面板，属于持久凭据，且不会随改密码失效：
		// 已开启密码登录时先校验当前管理员密码，防止被盗会话无声地植入后门；已启用双重验证时再完成二次验证。
		// 添加只能用动态验证码完成二次验证，不能用已有通行密钥代替
		if !ma.passkeyRequirePassword(c, req.Password) {
			return
		}
		if !ma.passkeyRequireTOTP(c, req.Code, "Passkey register failed") {
			return
		}
		creation, err := beginPasskeyRegistration(c, binding, user.Login, name)
		if err != nil {
			c.JSON(http.StatusOK, model.Response{Code: http.StatusBadRequest, Message: err.Error()})
			return
		}
		c.JSON(http.StatusOK, model.Response{Code: http.StatusOK, Result: creation})

	case "register":
		if !singleton.Conf.PasswordLoginActive() && !singleton.Conf.TwoFactorActive() {
			c.JSON(http.StatusOK, model.Response{Code: http.StatusForbidden, Message: "仅使用 OAuth 登录时，需先开启双重验证才能添加通行密钥"})
			return
		}
		row, err := finishPasskeyRegistration(c, binding, req.Credential)
		if err != nil {
			audit.Record(c, audit.TypeSecurity, "Passkey register failed", "passkey registration failed")
			c.JSON(http.StatusOK, model.Response{Code: http.StatusBadRequest, Message: err.Error()})
			return
		}
		c.JSON(http.StatusOK, model.Response{Code: http.StatusOK, Message: "Success"})
		audit.Record(c, audit.TypeSecurity, "Passkey registered",
			fmt.Sprintf("user: %s, passkey: %q, domain: %s", row.UserLogin, row.Name, row.RPID))

	case "delete":
		if req.ID == 0 {
			c.JSON(http.StatusOK, model.Response{Code: http.StatusBadRequest, Message: "请求错误"})
			return
		}
		var row model.Passkey
		if err := singleton.DB.Where("id = ?", req.ID).Limit(1).Find(&row).Error; err != nil || row.ID == 0 {
			c.JSON(http.StatusOK, model.Response{Code: http.StatusBadRequest, Message: "通行密钥不存在"})
			return
		}
		if !ma.passkeyRequireTOTP(c, req.Code, "Passkey delete failed") {
			return
		}
		passkeyMutationMu.Lock()
		deleteErr := singleton.DB.Unscoped().Delete(&model.Passkey{}, "id = ?", row.ID).Error
		if deleteErr == nil {
			singleton.RefreshPasskeyCount()
		}
		passkeyMutationMu.Unlock()
		if deleteErr != nil {
			c.JSON(http.StatusOK, model.Response{Code: http.StatusInternalServerError, Message: "删除失败，请稍后重试"})
			return
		}
		// 删除通常意味着设备丢失或凭据不再可信：注销除当前会话外的全部会话，并清空敏感操作授权
		singleton.DB.Unscoped().Where("token <> ?", user.Token).Delete(&model.User{})
		mygin.ResetTwoFactorGrants()
		// 返回被删凭据，前端据此通过 Signal API 让当前浏览器同步移除
		c.JSON(http.StatusOK, model.Response{
			Code:    http.StatusOK,
			Message: "Success",
			Result:  gin.H{"rpId": row.RPID, "credentialId": row.CredentialID},
		})
		audit.Record(c, audit.TypeSecurity, "Passkey deleted",
			fmt.Sprintf("passkey: %q, owner: %s, domain: %s; other sessions revoked", row.Name, row.UserLogin, row.RPID))

	default:
		c.JSON(http.StatusOK, model.Response{Code: http.StatusBadRequest, Message: "未知操作"})
	}
}

// passkeyGrant 校验通行密钥，为当前会话授予 mygin.TwoFactorGrantTTL 的敏感操作授权；与 totpGrant 对应。
func (ma *memberAPI) passkeyGrant(c *gin.Context, assertion string) {
	if !mygin.TwoFactorGrantRequired() {
		c.JSON(http.StatusOK, model.Response{Code: http.StatusOK})
		return
	}
	if !allowAuthRateLimitedCheck(c) {
		c.JSON(http.StatusOK, model.Response{Code: http.StatusTooManyRequests, Message: "请求过于频繁，请稍后再试"})
		return
	}
	if !singleton.PasskeyEnabled() {
		c.JSON(http.StatusOK, model.Response{Code: http.StatusBadRequest, Message: "未添加通行密钥"})
		return
	}
	if strings.TrimSpace(assertion) == "" {
		c.JSON(http.StatusOK, model.Response{Code: http.StatusBadRequest, Message: "请完成通行密钥验证"})
		return
	}
	if message := verifySessionPasskey(c, assertion); message != "" {
		audit.Record(c, audit.TypeSecurity, "Two-factor grant verification failed", "invalid passkey")
		c.JSON(http.StatusOK, model.Response{Code: http.StatusBadRequest, Message: message})
		return
	}
	if !mygin.GrantTwoFactor(c) {
		c.JSON(http.StatusOK, model.Response{Code: http.StatusForbidden, Message: "当前登录会话不支持敏感操作授权"})
		return
	}
	audit.Record(c, audit.TypeSecurity, "Two-factor grant issued",
		fmt.Sprintf("sensitive operations unlocked for %d minutes, method: passkey", int(mygin.TwoFactorGrantTTL.Minutes())))
	c.JSON(http.StatusOK, model.Response{
		Code: http.StatusOK,
		Result: gin.H{
			"enabled":        true,
			"grantRemaining": int(mygin.TwoFactorGrantTTL.Seconds()),
		},
	})
}

// passkeyRequireTOTP 启用双重验证后，添加和删除通行密钥均需单独校验动态验证码。
func (ma *memberAPI) passkeyRequireTOTP(c *gin.Context, code, auditAction string) bool {
	if !singleton.Conf.TwoFactorActive() {
		return true
	}
	if !allowAuthRateLimitedCheck(c) {
		c.JSON(http.StatusOK, model.Response{Code: http.StatusTooManyRequests, Message: "请求过于频繁，请稍后再试"})
		return false
	}
	if message := verifySessionTwoFactor(c, code); message != "" {
		if strings.TrimSpace(code) != "" {
			audit.Record(c, audit.TypeSecurity, auditAction, "invalid two-factor code")
		}
		c.JSON(http.StatusOK, model.Response{Code: http.StatusBadRequest, Message: message})
		return false
	}
	return true
}

// passkeyRequirePassword 已开启密码登录时校验当前管理员密码；未通过时写入响应并返回 false。
// 与登录页是否显示密码登录框的判断一致；未开启密码登录（仅 OAuth 登录）时直接放行。
// 密码错误与动态验证码共用每会话试错计数，防止持有被盗会话的人借此持续猜密码。
func (ma *memberAPI) passkeyRequirePassword(c *gin.Context, password string) bool {
	const tooManyFailures = "验证错误次数过多，请重新登录后再试"
	if !singleton.Conf.PasswordLoginActive() {
		return true
	}
	hash := singleton.Conf.Site.AdminPassword
	if !allowAuthRateLimitedCheck(c) {
		c.JSON(http.StatusOK, model.Response{Code: http.StatusTooManyRequests, Message: "请求过于频繁，请稍后再试"})
		return false
	}
	if mygin.TwoFactorGrantLocked(c) {
		c.JSON(http.StatusOK, model.Response{Code: http.StatusForbidden, Message: tooManyFailures})
		return false
	}
	if password == "" {
		c.JSON(http.StatusOK, model.Response{Code: http.StatusBadRequest, Message: "请输入当前管理员密码"})
		return false
	}
	if bcrypt.CompareHashAndPassword([]byte(hash), []byte(password)) != nil {
		message := "管理员密码错误"
		if mygin.RecordTwoFactorGrantFailure(c) <= 0 {
			message = tooManyFailures
		}
		audit.Record(c, audit.TypeSecurity, "Passkey register failed", "invalid admin password")
		c.JSON(http.StatusOK, model.Response{Code: http.StatusBadRequest, Message: message})
		return false
	}
	return true
}

// normalizePasskeyName 去除控制字符并限制长度；为空时按添加时间生成默认名称。
func normalizePasskeyName(name string) (string, string) {
	name = strings.TrimSpace(strings.Map(func(r rune) rune {
		if unicode.IsControl(r) {
			return -1
		}
		return r
	}, name))
	if name == "" {
		return "Passkey " + time.Now().In(singleton.Loc).Format("2006-01-02 15:04"), ""
	}
	if utf8.RuneCountInString(name) > passkeyMaxNameRunes {
		return "", fmt.Sprintf("名称不能超过 %d 个字符", passkeyMaxNameRunes)
	}
	return name, ""
}

// passkeyView 设置页展示的通行密钥信息。
type passkeyView struct {
	ID         uint64
	Name       string
	UserLogin  string
	RPID       string
	CreatedAt  string
	LastUsedAt string
	CurrentRP  bool // 是否属于当前访问域名，只有当前域名下的通行密钥可在本页使用
}

func listPasskeyViews(c *gin.Context) []passkeyView {
	var rows []model.Passkey
	if err := singleton.DB.Order("id").Find(&rows).Error; err != nil {
		return nil
	}
	rp, rpErr := passkeyRPFromRequest(c)
	views := make([]passkeyView, 0, len(rows))
	for _, row := range rows {
		v := passkeyView{
			ID:        row.ID,
			Name:      row.Name,
			UserLogin: row.UserLogin,
			RPID:      row.RPID,
			CreatedAt: row.CreatedAt.In(singleton.Loc).Format("2006-01-02 15:04"),
			CurrentRP: rpErr == nil && row.RPID == rp.ID,
		}
		if row.LastUsedAt != nil {
			v.LastUsedAt = row.LastUsedAt.In(singleton.Loc).Format("2006-01-02 15:04")
		}
		views = append(views, v)
	}
	return views
}

// passkeyLoginOptions 签发免密码登录使用的通行密钥验证选项。
func (oa *oauth2controller) passkeyLoginOptions(c *gin.Context) {
	if !allowAuthRateLimitedCheck(c) {
		c.JSON(http.StatusOK, model.Response{Code: http.StatusTooManyRequests, Message: "请求过于频繁，请稍后再试"})
		return
	}
	if !singleton.PasskeyEnabled() {
		c.JSON(http.StatusOK, model.Response{Code: http.StatusForbidden, Message: "未添加通行密钥"})
		return
	}
	// 未登录即可调用，单独限制请求体大小
	c.Request.Body = http.MaxBytesReader(c.Writer, c.Request.Body, passkeyOptionsMaxBodyBytes)
	var req struct {
		Ticket string `json:"ticket"`
	}
	// 空请求体即免密码登录；非空请求体必须是完整、合法的 JSON。
	payload, err := io.ReadAll(c.Request.Body)
	if err != nil {
		c.JSON(http.StatusOK, model.Response{Code: http.StatusBadRequest, Message: "请求错误"})
		return
	}
	if len(bytes.TrimSpace(payload)) != 0 {
		if err := json.Unmarshal(payload, &req); err != nil {
			c.JSON(http.StatusOK, model.Response{Code: http.StatusBadRequest, Message: "请求错误"})
			return
		}
	}

	if strings.TrimSpace(req.Ticket) != "" {
		c.JSON(http.StatusOK, model.Response{Code: http.StatusBadRequest, Message: "请使用动态验证码完成登录二次验证"})
		return
	}
	if !singleton.Conf.PasswordLoginActive() {
		c.JSON(http.StatusOK, model.Response{Code: http.StatusForbidden, Message: "未开启密码登录，无法使用通行密钥登录"})
		return
	}
	assertion, err := beginPasskeyAssertion(c, passkeyPurposeLogin, "")
	if err != nil {
		c.JSON(http.StatusOK, model.Response{Code: http.StatusBadRequest, Message: err.Error()})
		return
	}
	c.JSON(http.StatusOK, model.Response{Code: http.StatusOK, Result: assertion})
}

// passkeyLogin 校验免密码登录的通行密钥断言，成功后直接发放会话。
// 仅在开启密码登录时可用，此时添加通行密钥必须验证管理员密码。
func (oa *oauth2controller) passkeyLogin(c *gin.Context) {
	if !allowAuthRateLimitedCheck(c) {
		c.JSON(http.StatusOK, model.Response{Code: http.StatusTooManyRequests, Message: "请求过于频繁，请稍后再试"})
		return
	}
	if c.ContentType() == binding.MIMEPOSTForm {
		c.JSON(http.StatusOK, model.Response{Code: http.StatusBadRequest, Message: "请使用动态验证码完成登录二次验证"})
		return
	}
	if !singleton.PasskeyEnabled() {
		c.JSON(http.StatusOK, model.Response{Code: http.StatusForbidden, Message: "未添加通行密钥"})
		return
	}
	payload, err := io.ReadAll(io.LimitReader(c.Request.Body, passkeyMaxPayloadBytes+1))
	if err != nil {
		c.JSON(http.StatusOK, model.Response{Code: http.StatusBadRequest, Message: "请求错误"})
		return
	}
	if len(bytes.TrimSpace(payload)) == 0 {
		c.JSON(http.StatusOK, model.Response{Code: http.StatusBadRequest, Message: "请完成通行密钥验证"})
		return
	}
	if !singleton.Conf.PasswordLoginActive() {
		c.JSON(http.StatusOK, model.Response{Code: http.StatusForbidden, Message: "未开启密码登录，无法使用通行密钥登录"})
		return
	}
	row, err := finishPasskeyAssertion(c, string(payload), passkeyPurposeLogin, "")
	if err != nil {
		audit.Record(c, audit.TypeAuth, "Passkey login failed", "passkey verification failed")
		c.JSON(http.StatusOK, model.Response{Code: http.StatusForbidden, Message: err.Error()})
		return
	}
	// 通行密钥不受用户名限制：添加者仍在管理员名单中时用添加者用户名，
	// 否则取名单中的第一个，避免沿用已不在名单的旧用户名，在名单变更时被当作已移除的管理员注销。
	// 名单为空时退回添加者用户名。
	login := row.UserLogin
	firstAdmin := ""
	ownerListed := false
	for _, admin := range strings.Split(singleton.Conf.Oauth2.Admin, ",") {
		admin = strings.TrimSpace(admin)
		if admin == "" {
			continue
		}
		if firstAdmin == "" {
			firstAdmin = admin
		}
		if strings.EqualFold(admin, strings.TrimSpace(row.UserLogin)) {
			ownerListed = true
			break
		}
	}
	if !ownerListed && firstAdmin != "" {
		login = firstAdmin
	}
	user := model.User{
		Login:      login,
		Name:       "Admin",
		SuperAdmin: true,
	}
	// 与密码登录相同的独立会话：每次登录一条记录，3 天有效
	sessionToken, err := utils.NewSessionToken()
	if err != nil {
		c.JSON(http.StatusOK, model.Response{Code: http.StatusInternalServerError, Message: "系统错误"})
		return
	}
	user.Token = sessionToken.Hash
	user.TokenExpired = time.Now().UTC().AddDate(0, 0, 3)
	if err := user.SavePasswordSession(singleton.DB); err != nil {
		c.JSON(http.StatusOK, model.Response{Code: http.StatusInternalServerError, Message: "系统错误"})
		return
	}
	c.SetSameSite(http.SameSiteLaxMode)
	c.SetCookie(singleton.Conf.Site.CookieName, sessionToken.Plain, 60*60*24*3, "/", "", mygin.CookieSecure(c), true)
	mygin.SetCSRFCookie(c)

	c.JSON(http.StatusOK, model.Response{Code: http.StatusOK})
	audit.Record(c, audit.TypeAuth, "Passkey login succeeded", fmt.Sprintf("user: %s, passkey: %q, owner: %s", user.Login, row.Name, row.UserLogin))
}
