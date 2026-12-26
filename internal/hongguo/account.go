package hongguo

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"
)

var (
	// ErrAccountNotSignedIn indicates that no Hongguo account cookie was supplied.
	ErrAccountNotSignedIn = errors.New("请先登录红果账号")
	// ErrAccountExpired indicates that the Hongguo session cookie is invalid or expired.
	ErrAccountExpired = errors.New("红果账号会话已过期，请重新扫码登录")
)

// AccountSession holds a verified Hongguo account session.
type AccountSession struct {
	Cookie    string    `json:"cookie"`
	UserID    string    `json:"userId"`
	Nickname  string    `json:"nickname"`
	Avatar    string    `json:"avatar,omitempty"`
	UpdatedAt time.Time `json:"updatedAt,omitempty"`
}

// QRLoginChallenge carries a pending Hongguo website QR login challenge and its
// isolated cookie state.
type QRLoginChallenge struct {
	Token     string
	PNGData   []byte
	ExpiresAt time.Time

	cookies *accountCookieJar
}

// QRPollStatus describes the state of a QR login attempt.
type QRPollStatus string

const (
	QRStatusPending   QRPollStatus = "pending"
	QRStatusScanned   QRPollStatus = "scanned"
	QRStatusConfirmed QRPollStatus = "confirmed"
	QRStatusExpired   QRPollStatus = "expired"
)

// QRPollResult is the outcome of a single PollQRLogin call.
type QRPollResult struct {
	Status  QRPollStatus
	Session *AccountSession
}

const (
	defaultAccountWebBase     = "https://hongguoduanju.com"
	defaultAccountAPIHost     = "api5-normal-sinfonlinea.fqnovel.com"
	defaultAccountProfileHost = "api5-normal-lq.fqnovel.com"

	accountWebUA = "Mozilla/5.0 (Macintosh; Intel Mac OS X 10_15_7) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/141.0.0.0 Safari/537.36"

	accountReadVersionCode  = "72232"
	accountReadVersionName  = "7.2.2.32"
	accountWriteVersionCode = "73932"
	accountWriteVersionName = "7.3.9.32"

	accountReadUA  = "com.phoenix.read/72232 (Linux; U; Android 16; zh_CN; 25053RT47C; Build/BP2A.250605.031.A3)"
	accountWriteUA = "com.phoenix.read/73932 (Linux; U; Android 16; zh_CN; 25053RT47C; Build/BP2A.250605.031.A3)"

	accountMaxResponseBytes = 2 << 20
	accountMaxCookieLength  = 32768
	accountMaxRedirects     = 5
)

// Package-level hooks for tests to substitute upstream origins, transport, clock
// and device registration without touching existing files.
var (
	accountWebBase        = defaultAccountWebBase
	accountAPIHost        = defaultAccountAPIHost
	accountProfileHost    = defaultAccountProfileHost
	accountAPIScheme      = "https"
	accountHTTPClient     *http.Client
	accountNow            = time.Now
	accountRegisterDevice = newDevice
)

var (
	accountDeviceMu sync.Mutex
	accountDevice   *device

	accountUserIDPattern       = regexp.MustCompile(`^[1-9][0-9]{0,29}$`)
	accountDeviceIDPattern     = regexp.MustCompile(`^[0-9]{1,30}$`)
	accountCDIDPattern         = regexp.MustCompile(`(?i)^[a-f0-9-]{36}$`)
	accountPlaceholderNameRe   = regexp.MustCompile(`^用户\d{5,}$`)
	accountHTMLTagRe           = regexp.MustCompile(`<[^>]*>`)
	accountMultiSpaceRe        = regexp.MustCompile(`\s+`)
	accountRedactURLRe         = regexp.MustCompile(`(?i)https?://\S+`)
	accountRedactCookieTokenRe = regexp.MustCompile(`(?i)(sessionid_ss|sessionid|sid_tt|sid_guard|uid_tt_ss|uid_tt|odin_tt|passport_csrf_token)\s*=\s*[^;\s,&"']+`)
	accountRedactHeaderRe      = regexp.MustCompile(`(?i)(?:cookie|authorization|x-tt-token|x-tt-passport-csrf-token)\s*:\s*[^\r\n]+`)
)

var accountWebCommonQuery = [][2]string{
	{"aid", "513755"},
	{"passport_jssdk_version", "3.4.10"},
	{"passport_jssdk_type", "normal"},
	{"account_sdk_source", "web"},
	{"is_from_ttaccountsdk", "1"},
	{"language", "zh"},
}

type accountCookieJar struct {
	mu     sync.Mutex
	order  []string
	values map[string]string
}

func newAccountCookieJar(raw string) *accountCookieJar {
	jar := &accountCookieJar{values: make(map[string]string)}
	jar.absorbHeader(raw)
	return jar
}

func (j *accountCookieJar) absorbHeader(raw string) {
	if j == nil || raw == "" {
		return
	}
	j.mu.Lock()
	defer j.mu.Unlock()
	for _, part := range strings.Split(raw, ";") {
		at := strings.IndexByte(part, '=')
		if at <= 0 {
			continue
		}
		name := strings.TrimSpace(part[:at])
		val := strings.TrimSpace(part[at+1:])
		if name == "" {
			continue
		}
		if _, ok := j.values[name]; !ok {
			j.order = append(j.order, name)
		}
		j.values[name] = val
	}
}

func (j *accountCookieJar) absorbResponse(res *http.Response) {
	if j == nil || res == nil {
		return
	}
	lines := res.Header.Values("Set-Cookie")
	if len(lines) == 0 {
		return
	}
	j.mu.Lock()
	defer j.mu.Unlock()
	for _, line := range lines {
		pair := line
		if semi := strings.IndexByte(pair, ';'); semi >= 0 {
			pair = pair[:semi]
		}
		at := strings.IndexByte(pair, '=')
		if at <= 0 {
			continue
		}
		name := strings.TrimSpace(pair[:at])
		val := strings.TrimSpace(pair[at+1:])
		if name == "" {
			continue
		}
		if _, ok := j.values[name]; !ok {
			j.order = append(j.order, name)
		}
		j.values[name] = val
	}
}

func (j *accountCookieJar) header() string {
	if j == nil {
		return ""
	}
	j.mu.Lock()
	defer j.mu.Unlock()
	parts := make([]string, 0, len(j.order))
	for _, name := range j.order {
		if val := j.values[name]; name != "" && val != "" {
			parts = append(parts, name+"="+val)
		}
	}
	return strings.Join(parts, "; ")
}

func (j *accountCookieJar) hasSession() bool {
	if j == nil {
		return false
	}
	j.mu.Lock()
	defer j.mu.Unlock()
	return j.values["sessionid"] != "" || j.values["sessionid_ss"] != ""
}

func (j *accountCookieJar) get(name string) string {
	if j == nil {
		return ""
	}
	j.mu.Lock()
	defer j.mu.Unlock()
	return j.values[name]
}

func getAccountHTTPClient() *http.Client {
	base := accountHTTPClient
	if base == nil {
		base = httpClient
	}
	c := *base
	if c.Timeout <= 0 || c.Timeout > 15*time.Second {
		c.Timeout = 15 * time.Second
	}
	// Never follow redirects automatically so redirect hosts are always verified
	// and Set-Cookie headers on every hop are captured into the challenge jar.
	c.CheckRedirect = func(*http.Request, []*http.Request) error {
		return http.ErrUseLastResponse
	}
	return &c
}

func accountWebOrigin() (*url.URL, string, error) {
	base := strings.TrimRight(strings.TrimSpace(accountWebBase), "/")
	if base == "" {
		base = defaultAccountWebBase
	}
	parsed, err := url.Parse(base)
	if err != nil || parsed.Scheme == "" || parsed.Host == "" {
		return nil, "", errors.New("红果官网地址配置无效")
	}
	return parsed, base, nil
}

// StartQRLogin requests a fresh website login QR code from hongguoduanju.com.
func StartQRLogin(ctx context.Context) (*QRLoginChallenge, error) {
	_, base, err := accountWebOrigin()
	if err != nil {
		return nil, err
	}
	jar := newAccountCookieJar("")
	params := url.Values{}
	params.Set("next", base+"/")
	payload, _, err := accountWebJSON(ctx, "/passport/web/get_qrcode/", params, jar)
	if err != nil {
		return nil, err
	}
	data, err := accountResponseData(payload)
	if err != nil {
		return nil, err
	}
	token := strings.TrimSpace(jsonString(data["token"]))
	rawQR := strings.TrimSpace(jsonString(data["qrcode"]))
	if token == "" || rawQR == "" {
		return nil, errors.New("红果登录二维码格式已变化")
	}
	pngData, err := decodeQRBase64(rawQR)
	if err != nil {
		return nil, err
	}
	now := accountNow()
	ttl := parseQRExpirySeconds(data["expire_time"], now)
	return &QRLoginChallenge{
		Token:     token,
		PNGData:   pngData,
		ExpiresAt: now.Add(time.Duration(ttl) * time.Second),
		cookies:   jar,
	}, nil
}

// PollQRLogin checks the current status of a website QR login challenge.
// Once confirmed, it follows at most 5 validated redirects to collect session
// cookies, verifies the account session, and best-effort enriches the profile.
func PollQRLogin(ctx context.Context, ch *QRLoginChallenge) (*QRPollResult, error) {
	if ch == nil || strings.TrimSpace(ch.Token) == "" {
		return nil, errors.New("扫码会话无效，请重新获取二维码")
	}
	if !ch.ExpiresAt.IsZero() && !accountNow().Before(ch.ExpiresAt) {
		return &QRPollResult{Status: QRStatusExpired}, nil
	}
	jar := ch.cookies
	if jar == nil {
		jar = newAccountCookieJar("")
	}
	_, base, err := accountWebOrigin()
	if err != nil {
		return nil, err
	}
	params := url.Values{}
	params.Set("next", base+"/")
	params.Set("token", ch.Token)
	payload, _, err := accountWebJSON(ctx, "/passport/web/check_qrconnect/", params, jar)
	if err != nil {
		return nil, err
	}
	data, err := accountResponseData(payload)
	if err != nil {
		return nil, err
	}
	status := strings.ToLower(strings.TrimSpace(jsonString(data["status"])))
	switch status {
	case "5", "expired":
		return &QRPollResult{Status: QRStatusExpired}, nil
	case "2", "scanned":
		return &QRPollResult{Status: QRStatusScanned}, nil
	case "3", "confirmed":
	default:
		return &QRPollResult{Status: QRStatusPending}, nil
	}

	if redirectURL := strings.TrimSpace(jsonString(data["redirect_url"])); redirectURL != "" {
		if err := followQRRedirect(ctx, redirectURL, jar); err != nil {
			return nil, err
		}
	}
	if !jar.hasSession() {
		return &QRPollResult{Status: QRStatusPending}, nil
	}

	session, err := VerifyAccountCookie(ctx, jar.header())
	if err != nil {
		return nil, err
	}
	// Best-effort profile enrichment: failure must not block login.
	enrichCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	_ = EnrichAccountProfile(enrichCtx, session)
	return &QRPollResult{
		Status:  QRStatusConfirmed,
		Session: session,
	}, nil
}

// VerifyAccountCookie validates a Hongguo website cookie via
// /passport/account/info/v2/ and returns the verified AccountSession.
func VerifyAccountCookie(ctx context.Context, cookie string) (*AccountSession, error) {
	cleaned, err := validateAccountCookie(cookie)
	if err != nil {
		return nil, err
	}
	jar := newAccountCookieJar(cleaned)
	payload, status, err := accountWebJSON(ctx, "/passport/account/info/v2/", nil, jar)
	if err != nil {
		if status == http.StatusUnauthorized || status == http.StatusForbidden {
			return nil, fmt.Errorf("%w: HTTP %d", ErrAccountExpired, status)
		}
		return nil, err
	}
	if authErr := detectAccountAuthError(payload); authErr != nil {
		return nil, authErr
	}
	data, err := accountResponseData(payload)
	if err != nil {
		if isAuthFailureMessage(err.Error()) {
			return nil, fmt.Errorf("%w: %s", ErrAccountExpired, err.Error())
		}
		return nil, err
	}
	userID := extractPassportUserID(data)
	if userID == "" {
		return nil, fmt.Errorf("%w: 未返回有效账号编号", ErrAccountExpired)
	}
	nickname := cleanAccountText(accountFirstNonEmpty(
		jsonString(data["screen_name"]),
		jsonString(data["name"]),
		jsonString(data["username"]),
	))
	if nickname == "" {
		nickname = "红果用户"
	}
	avatar := cleanAccountAvatarURL(accountFirstNonEmpty(
		jsonString(data["avatar_url"]),
		jsonString(data["avatar"]),
	))
	finalCookie := jar.header()
	if finalCookie == "" {
		finalCookie = cleaned
	}
	return &AccountSession{
		Cookie:    finalCookie,
		UserID:    userID,
		Nickname:  nickname,
		Avatar:    avatar,
		UpdatedAt: accountNow(),
	}, nil
}

// EnrichAccountProfile fetches the user's real App nickname and avatar via
// signed read endpoints (/reading/user/info/v1/ with fallback to
// /reading/user/profile/get/v) and updates session in place.
func EnrichAccountProfile(ctx context.Context, session *AccountSession) error {
	if session == nil {
		return ErrAccountNotSignedIn
	}
	cookie, err := validateAccountCookie(session.Cookie)
	if err != nil {
		return err
	}
	raw, err := doSignedAccountJSON(ctx, http.MethodGet, accountProfileHost, "/reading/user/info/v1/", nil, nil, cookie, nil)
	if err != nil {
		return err
	}
	if authErr := detectAccountAuthError(raw); authErr != nil {
		return authErr
	}
	name, avatar := extractAppProfile(raw)
	if (name == "" || isPlaceholderNickname(name) || avatar == "") && session.UserID != "" {
		params := url.Values{}
		params.Set("target_user_id", session.UserID)
		params.Set("user_id", session.UserID)
		if profRaw, profErr := doSignedAccountJSON(ctx, http.MethodGet, accountProfileHost, "/reading/user/profile/get/v", params, nil, cookie, nil); profErr == nil {
			if authErr := detectAccountAuthError(profRaw); authErr == nil {
				pName, pAvatar := extractAppProfile(profRaw)
				if pName != "" && (name == "" || (isPlaceholderNickname(name) && !isPlaceholderNickname(pName))) {
					name = pName
				}
				if avatar == "" && pAvatar != "" {
					avatar = pAvatar
				}
			}
		}
	}
	changed := false
	if name != "" && (!isPlaceholderNickname(name) || isPlaceholderNickname(session.Nickname)) && name != session.Nickname {
		session.Nickname = name
		changed = true
	}
	if avatar != "" && avatar != session.Avatar {
		session.Avatar = avatar
		changed = true
	}
	if changed {
		session.UpdatedAt = accountNow()
	}
	return nil
}

// RedactAccountError scrubs URLs, auth headers and sensitive session cookies
// from error text before surfacing or logging it.
func RedactAccountError(err error) string {
	if err == nil {
		return ""
	}
	msg := err.Error()
	msg = accountRedactURLRe.ReplaceAllString(msg, "[地址]")
	msg = accountRedactCookieTokenRe.ReplaceAllString(msg, "$1=[已隐藏]")
	msg = accountRedactHeaderRe.ReplaceAllString(msg, "[已隐藏]")
	msg = strings.NewReplacer("\r", " ", "\n", " ").Replace(msg)
	return strings.TrimSpace(msg)
}

func validateAccountCookie(cookie string) (string, error) {
	cleaned := strings.TrimSpace(cookie)
	if cleaned == "" {
		return "", ErrAccountNotSignedIn
	}
	if len(cleaned) > accountMaxCookieLength || strings.ContainsAny(cleaned, "\r\n\x00") {
		return "", errors.New("登录态无效，请重新扫码登录")
	}
	return cleaned, nil
}

func accountWebJSON(ctx context.Context, path string, extra url.Values, jar *accountCookieJar) (map[string]any, int, error) {
	baseURL, baseStr, err := accountWebOrigin()
	if err != nil {
		return nil, 0, err
	}
	u := baseURL.ResolveReference(&url.URL{Path: path})
	q := url.Values{}
	for _, kv := range accountWebCommonQuery {
		q.Set(kv[0], kv[1])
	}
	for k, vals := range extra {
		if len(vals) > 0 {
			q.Set(k, vals[0])
		}
	}
	u.RawQuery = q.Encode()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u.String(), nil)
	if err != nil {
		return nil, 0, err
	}
	req.Header.Set("User-Agent", accountWebUA)
	req.Header.Set("Referer", baseStr+"/")
	req.Header.Set("Origin", baseStr)
	req.Header.Set("Accept", "application/json, text/javascript")
	if cookie := jar.header(); cookie != "" {
		req.Header.Set("Cookie", cookie)
	}
	res, err := getAccountHTTPClient().Do(req)
	if err != nil {
		return nil, 0, fmt.Errorf("红果官网请求失败：%w", err)
	}
	defer res.Body.Close()
	jar.absorbResponse(res)
	body, err := io.ReadAll(io.LimitReader(res.Body, accountMaxResponseBytes+1))
	if err != nil {
		return nil, res.StatusCode, fmt.Errorf("读取红果官网响应失败：%w", err)
	}
	if res.StatusCode != http.StatusOK {
		return nil, res.StatusCode, fmt.Errorf("红果网页登录请求失败（HTTP %d）", res.StatusCode)
	}
	if len(bytes.TrimSpace(body)) == 0 || len(body) > accountMaxResponseBytes {
		return nil, res.StatusCode, errors.New("红果网页登录响应异常")
	}
	payload, err := decodeJSONMap(body)
	if err != nil {
		return nil, res.StatusCode, errors.New("红果网页登录响应格式异常")
	}
	return payload, res.StatusCode, nil
}

func followQRRedirect(ctx context.Context, rawTarget string, jar *accountCookieJar) error {
	baseURL, baseStr, err := accountWebOrigin()
	if err != nil {
		return err
	}
	target, err := baseURL.Parse(rawTarget)
	if err != nil {
		return errors.New("登录确认跳转地址无效")
	}
	client := getAccountHTTPClient()
	for hops := 0; hops <= accountMaxRedirects; hops++ {
		if !isAllowedQRRedirect(target, baseURL) {
			return errors.New("登录确认跳转到了不支持的站点")
		}
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, target.String(), nil)
		if err != nil {
			return err
		}
		req.Header.Set("User-Agent", accountWebUA)
		req.Header.Set("Referer", baseStr+"/")
		if cookie := jar.header(); cookie != "" {
			req.Header.Set("Cookie", cookie)
		}
		res, err := client.Do(req)
		if err != nil {
			return fmt.Errorf("登录确认请求失败：%w", err)
		}
		jar.absorbResponse(res)
		_, _ = io.Copy(io.Discard, io.LimitReader(res.Body, 64<<10))
		res.Body.Close()
		switch res.StatusCode {
		case http.StatusMovedPermanently, http.StatusFound, http.StatusSeeOther,
			http.StatusTemporaryRedirect, http.StatusPermanentRedirect:
			if hops == accountMaxRedirects {
				return errors.New("登录确认跳转次数过多")
			}
			loc := strings.TrimSpace(res.Header.Get("Location"))
			if loc == "" {
				return fmt.Errorf("登录确认跳转缺少目标地址（HTTP %d）", res.StatusCode)
			}
			next, parseErr := target.Parse(loc)
			if parseErr != nil {
				return errors.New("登录确认跳转地址无效")
			}
			target = next
		case http.StatusOK:
			return nil
		default:
			return fmt.Errorf("登录确认失败（HTTP %d）", res.StatusCode)
		}
	}
	return errors.New("登录确认跳转次数过多")
}

func isAllowedQRRedirect(u *url.URL, baseURL *url.URL) bool {
	if u == nil || u.User != nil {
		return false
	}
	scheme := strings.ToLower(u.Scheme)
	host := strings.ToLower(u.Hostname())
	port := u.Port()
	if scheme == "https" && (port == "" || port == "443") &&
		(host == "hongguoduanju.com" || strings.HasSuffix(host, ".hongguoduanju.com")) {
		return true
	}
	// In tests where accountWebBase points to a local httptest.Server, allow
	// redirects staying on that exact test origin.
	if baseURL != nil && !strings.EqualFold(baseURL.Hostname(), "hongguoduanju.com") {
		if strings.EqualFold(u.Scheme, baseURL.Scheme) && strings.EqualFold(u.Host, baseURL.Host) {
			return true
		}
	}
	return false
}

func decodeQRBase64(raw string) ([]byte, error) {
	s := strings.TrimSpace(raw)
	if idx := strings.Index(strings.ToLower(s), "base64,"); idx >= 0 {
		s = s[idx+len("base64,"):]
	}
	s = strings.Map(func(r rune) rune {
		if r == ' ' || r == '\t' || r == '\r' || r == '\n' {
			return -1
		}
		return r
	}, s)
	if s == "" {
		return nil, errors.New("红果登录二维码数据为空")
	}
	data, err := base64.StdEncoding.DecodeString(s)
	if err != nil {
		data, err = base64.RawStdEncoding.DecodeString(s)
		if err != nil {
			return nil, errors.New("红果登录二维码解码失败")
		}
	}
	if len(data) == 0 {
		return nil, errors.New("红果登录二维码数据为空")
	}
	return data, nil
}

func parseQRExpirySeconds(raw any, now time.Time) int64 {
	const defaultTTL = int64(180)
	v, ok := jsonInt64(raw)
	if !ok || v <= 0 {
		return defaultTTL
	}
	ttl := v
	if v > 1_000_000_000 {
		ttl = v - now.Unix()
	}
	if ttl < 1 {
		ttl = 1
	}
	if ttl > 600 {
		ttl = 600
	}
	return ttl
}

func decodeJSONMap(body []byte) (map[string]any, error) {
	dec := json.NewDecoder(bytes.NewReader(body))
	dec.UseNumber()
	var m map[string]any
	if err := dec.Decode(&m); err != nil {
		return nil, err
	}
	if m == nil {
		return nil, errors.New("JSON 内容为空")
	}
	return m, nil
}

func accountResponseData(payload map[string]any) (map[string]any, error) {
	if payload == nil {
		return nil, errors.New("红果账号接口返回格式异常")
	}
	if msg := strings.TrimSpace(jsonString(payload["message"])); msg != "" && !strings.EqualFold(msg, "success") {
		desc := msg
		if data, ok := payload["data"].(map[string]any); ok {
			if d := strings.TrimSpace(jsonString(data["description"])); d != "" {
				desc = d
			}
		}
		cleaned := cleanAccountText(desc)
		if cleaned == "" {
			cleaned = "红果账号操作未完成"
		}
		return nil, errors.New(cleaned)
	}
	if codeRaw, exists := payload["code"]; exists && codeRaw != nil {
		code := strings.TrimSpace(jsonString(codeRaw))
		if code != "" && code != "0" {
			msg := cleanAccountText(accountFirstNonEmpty(jsonString(payload["message"]), jsonString(payload["msg"])))
			if msg == "" {
				msg = fmt.Sprintf("红果账号接口返回错误（%s）", code)
			}
			return nil, errors.New(msg)
		}
	}
	data, ok := payload["data"].(map[string]any)
	if !ok || data == nil {
		return nil, errors.New("红果账号接口返回内容为空")
	}
	return data, nil
}

func detectAccountAuthError(payload map[string]any) error {
	if payload == nil {
		return nil
	}
	checkCode := func(v any) string {
		if v == nil {
			return ""
		}
		return strings.TrimSpace(jsonString(v))
	}
	var codes []string
	var texts []string
	if data, ok := payload["data"].(map[string]any); ok && data != nil {
		if c := checkCode(data["error_code"]); c != "" && c != "0" {
			codes = append(codes, c)
		}
		texts = append(texts, jsonString(data["description"]), jsonString(data["message"]), jsonString(data["prompts"]))
	}
	if c := checkCode(payload["error_code"]); c != "" && c != "0" {
		codes = append(codes, c)
	}
	if c := checkCode(payload["code"]); c != "" && c != "0" {
		codes = append(codes, c)
	}
	texts = append(texts, jsonString(payload["message"]), jsonString(payload["msg"]))
	for _, c := range codes {
		if c == "1009" || c == "8" {
			return fmt.Errorf("%w（错误码 %s）", ErrAccountExpired, c)
		}
	}
	for _, t := range texts {
		if isAuthFailureMessage(t) {
			return fmt.Errorf("%w：%s", ErrAccountExpired, cleanAccountText(t))
		}
	}
	return nil
}

func isAuthFailureMessage(s string) bool {
	lower := strings.ToLower(strings.TrimSpace(s))
	if lower == "" {
		return false
	}
	for _, kw := range []string{"未登录", "登录失效", "登录已过期", "登录态", "会话过期", "会话已过期", "重新登录", "session expired", "not login", "invalid session"} {
		if strings.Contains(lower, kw) {
			return true
		}
	}
	return false
}

func extractPassportUserID(data map[string]any) string {
	for _, key := range []string{"user_id_str", "user_id"} {
		s := strings.TrimSpace(jsonString(data[key]))
		if accountUserIDPattern.MatchString(s) {
			return s
		}
	}
	return ""
}

func extractAppProfile(raw map[string]any) (nickname, avatar string) {
	data, ok := raw["data"].(map[string]any)
	if !ok || data == nil {
		return "", ""
	}
	var candidates []map[string]any
	addMap := func(v any) {
		if m, ok := v.(map[string]any); ok && m != nil {
			candidates = append(candidates, m)
		}
	}
	if ugc, ok := data["ugc_user"].(map[string]any); ok {
		addMap(ugc["base_info"])
	}
	if ui, ok := data["user_info"].(map[string]any); ok {
		addMap(ui["base_info"])
		addMap(ui)
	}
	addMap(data["profile"])
	addMap(data["author_info"])
	addMap(data)

	for _, obj := range candidates {
		if nickname == "" {
			nickname = cleanAccountText(accountFirstNonEmpty(
				jsonString(obj["user_name"]),
				jsonString(obj["screen_name"]),
				jsonString(obj["name"]),
				jsonString(obj["nickname"]),
			))
		}
		if avatar == "" {
			avatar = cleanAccountAvatarURL(accountFirstNonEmpty(
				jsonString(obj["user_avatar"]),
				jsonString(obj["expand_user_avatar"]),
				jsonString(obj["avatar_url"]),
				jsonString(obj["expand_avatar_url"]),
				jsonString(obj["avatar"]),
			))
		}
		if nickname != "" && avatar != "" {
			break
		}
	}
	return nickname, avatar
}

func isPlaceholderNickname(s string) bool {
	t := cleanAccountText(s)
	return t == "" || t == "红果用户" || accountPlaceholderNameRe.MatchString(t)
}

func cleanAccountText(s string) string {
	s = accountHTMLTagRe.ReplaceAllString(s, "")
	s = strings.NewReplacer(
		"&amp;", "&",
		"&lt;", "<",
		"&gt;", ">",
		"&quot;", `"`,
		"&#39;", "'",
	).Replace(s)
	return strings.TrimSpace(accountMultiSpaceRe.ReplaceAllString(s, " "))
}

func cleanAccountAvatarURL(raw string) string {
	s := cleanURL(raw)
	if s == "" {
		return ""
	}
	if strings.HasPrefix(s, "//") {
		s = "https:" + s
	}
	u, err := url.Parse(s)
	if err != nil || (u.Scheme != "https" && u.Scheme != "http") || u.Host == "" {
		return ""
	}
	if strings.HasSuffix(strings.ToLower(u.Path), ".heic") {
		return ""
	}
	return u.String()
}

func validAccountDevice(dev *device) bool {
	if dev == nil {
		return false
	}
	if !accountDeviceIDPattern.MatchString(dev.DeviceID) || strings.Trim(dev.DeviceID, "0") == "" {
		return false
	}
	if !accountDeviceIDPattern.MatchString(dev.IID) || strings.Trim(dev.IID, "0") == "" {
		return false
	}
	return accountCDIDPattern.MatchString(dev.CDID)
}

func getAccountDevice(ctx context.Context, reset bool) (*device, error) {
	accountDeviceMu.Lock()
	if reset {
		accountDevice = nil
	} else if validAccountDevice(accountDevice) {
		dev := accountDevice
		accountDeviceMu.Unlock()
		return dev, nil
	}
	accountDeviceMu.Unlock()

	dev, err := accountRegisterDevice(ctx)
	if err != nil {
		return nil, err
	}
	if !validAccountDevice(dev) {
		return nil, errors.New("账号设备身份无效")
	}

	accountDeviceMu.Lock()
	accountDevice = dev
	accountDeviceMu.Unlock()
	return dev, nil
}

// signedAccountRequest builds a signed Hongguo App account request following
// app-source.js lines 550-590: write requests (body != nil) use 73932/7.3.9.32
// and read requests use 72232/7.2.2.32.
func signedAccountRequest(
	ctx context.Context,
	method, host, apiPath string,
	params url.Values,
	body []byte,
	dev *device,
	cookie string,
	extraHeaders map[string]string,
	now time.Time,
) (*http.Request, error) {
	if !validAccountDevice(dev) {
		return nil, errors.New("账号设备身份无效")
	}
	write := body != nil
	versionCode := accountReadVersionCode
	versionName := accountReadVersionName
	ua := accountReadUA
	if write {
		versionCode = accountWriteVersionCode
		versionName = accountWriteVersionName
		ua = accountWriteUA
	}

	q := url.Values{}
	for k, v := range activeProfile().baseDeviceQuery() {
		q.Set(k, v)
	}
	q.Set("version_code", versionCode)
	q.Set("version_name", versionName)
	q.Set("manifest_version_code", versionCode)
	q.Set("update_version_code", versionCode)
	q.Set("pv_player", versionCode)
	q.Set("device_id", dev.DeviceID)
	q.Set("iid", dev.IID)
	q.Set("cdid", dev.CDID)
	for k, vals := range params {
		q[k] = append([]string(nil), vals...)
	}

	ts := uint32(now.Unix())
	q.Set("ts", strconv.FormatUint(uint64(ts), 10))
	bodyHash := signingBodyHash(body)

	for n := 0; n < 128; n++ {
		ticket := strconv.FormatInt(now.UnixMilli()+int64(n), 10)
		q.Set("_rticket", ticket)
		query := strings.ReplaceAll(q.Encode(), "+", "%20")
		queryHash := sm3([]byte(query))
		if signingBranch(queryHash, bodyHash[:], ts) != 0 {
			continue
		}
		var bodyReader io.Reader
		if body != nil {
			bodyReader = bytes.NewReader(body)
		}
		targetURL := fmt.Sprintf("%s://%s%s?%s", accountAPIScheme, host, apiPath, query)
		req, err := http.NewRequestWithContext(ctx, method, targetURL, bodyReader)
		if err != nil {
			return nil, err
		}
		req.Header.Set("User-Agent", ua)
		req.Header.Set("Accept", "application/json; charset=utf-8,application/x-protobuf")
		req.Header.Set("x-ss-req-ticket", ticket)
		req.Header.Set("x-tt-request-tag", "t=0;n=0")
		req.Header.Set("sdk-version", "2")
		req.Header.Set("passport-sdk-version", "50561")
		req.Header.Set("x-xs-from-web", "0")
		req.Header.Set("x-khronos", strconv.FormatUint(uint64(ts), 10))
		req.Header.Set("x-ladon", base64.StdEncoding.EncodeToString(be32(ts)))
		req.Header.Set("x-argus", base64.StdEncoding.EncodeToString(le32(ts)))
		req.Header.Set("x-gorgon", xGorgon(query, body, ts, uint16(random32())))
		req.Header.Set("x-helios", helios(ts, random32()))
		req.Header.Set("x-medusa", buildMedusa(query, body, ts, dev, signingNonce, signingStarted, random32, versionName))
		req.Header.Set("x-tt-dt", "")
		if body != nil {
			req.Header.Set("Content-Type", "application/json; charset=utf-8")
			req.Header.Set("x-ss-stub", strings.ToUpper(hex.EncodeToString(bodyHash[:])))
		}
		if cleanedCookie := strings.TrimSpace(cookie); cleanedCookie != "" {
			req.Header.Set("Cookie", cleanedCookie)
			if csrf := extractCookieValue(cleanedCookie, "passport_csrf_token"); csrf != "" {
				req.Header.Set("x-tt-passport-csrf-token", csrf)
			}
		}
		for k, v := range extraHeaders {
			if strings.TrimSpace(k) != "" && v != "" {
				req.Header.Set(k, v)
			}
		}
		return req, nil
	}
	return nil, errors.New("无法生成账号请求签名")
}

func doSignedAccountJSON(
	ctx context.Context,
	method, host, apiPath string,
	params url.Values,
	body []byte,
	cookie string,
	extraHeaders map[string]string,
) (map[string]any, error) {
	var lastErr error
	for attempt := 0; attempt < 2; attempt++ {
		dev, err := getAccountDevice(ctx, attempt > 0)
		if err != nil {
			return nil, err
		}
		req, err := signedAccountRequest(ctx, method, host, apiPath, params, body, dev, cookie, extraHeaders, accountNow())
		if err != nil {
			return nil, err
		}
		res, err := getAccountHTTPClient().Do(req)
		if err != nil {
			return nil, fmt.Errorf("红果账号接口请求失败：%w", err)
		}
		rawBody, readErr := readJSONResponse(res)
		if readErr != nil {
			var statusErr *apiStatusError
			if errors.As(readErr, &statusErr) && (statusErr.status == http.StatusUnauthorized || statusErr.status == http.StatusForbidden) {
				return nil, fmt.Errorf("%w: HTTP %d", ErrAccountExpired, statusErr.status)
			}
			lastErr = readErr
			if errors.Is(readErr, errEmpty) && attempt == 0 {
				continue
			}
			return nil, readErr
		}
		payload, decErr := decodeJSONMap(rawBody)
		if decErr != nil {
			return nil, errors.New("红果账号接口响应格式异常")
		}
		if isDeviceErrorPayload(payload) && attempt == 0 {
			lastErr = errors.New("红果账号设备态异常")
			continue
		}
		return payload, nil
	}
	return nil, lastErr
}

func isDeviceErrorPayload(payload map[string]any) bool {
	if payload == nil {
		return false
	}
	for _, raw := range []any{payload["message"], payload["msg"]} {
		lower := strings.ToLower(jsonString(raw))
		if strings.Contains(lower, "device") && (strings.Contains(lower, "invalid") || strings.Contains(lower, "register")) {
			return true
		}
	}
	return false
}

func extractCookieValue(cookie, name string) string {
	for _, part := range strings.Split(cookie, ";") {
		at := strings.IndexByte(part, '=')
		if at <= 0 {
			continue
		}
		if strings.TrimSpace(part[:at]) == name {
			return strings.TrimSpace(part[at+1:])
		}
	}
	return ""
}

func jsonString(v any) string {
	switch x := v.(type) {
	case nil:
		return ""
	case string:
		return x
	case json.Number:
		return x.String()
	case float64:
		return strconv.FormatFloat(x, 'f', -1, 64)
	case int:
		return strconv.Itoa(x)
	case int64:
		return strconv.FormatInt(x, 10)
	case bool:
		return strconv.FormatBool(x)
	default:
		return fmt.Sprint(x)
	}
}

func jsonInt64(v any) (int64, bool) {
	switch x := v.(type) {
	case json.Number:
		if n, err := x.Int64(); err == nil {
			return n, true
		}
		if f, err := x.Float64(); err == nil {
			return int64(f), true
		}
	case string:
		s := strings.TrimSpace(x)
		if s == "" {
			return 0, false
		}
		if n, err := strconv.ParseInt(s, 10, 64); err == nil {
			return n, true
		}
		if f, err := strconv.ParseFloat(s, 64); err == nil {
			return int64(f), true
		}
	case float64:
		return int64(x), true
	case int64:
		return x, true
	case int:
		return int64(x), true
	}
	return 0, false
}

func accountFirstNonEmpty(vals ...string) string {
	for _, v := range vals {
		if strings.TrimSpace(v) != "" {
			return v
		}
	}
	return ""
}
