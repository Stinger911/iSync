package real

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/Stinger911/iSync/internal/apiclient"
)

// accountInfo is the subset of accountLogin/validate responses we use.
type accountInfo struct {
	DsInfo *struct {
		Dsid       json.RawMessage `json:"dsid"`
		HsaVersion int             `json:"hsaVersion"`
	} `json:"dsInfo"`
	HsaChallengeRequired bool `json:"hsaChallengeRequired"`
	HsaTrustedBrowser    bool `json:"hsaTrustedBrowser"`
	Webservices          map[string]struct {
		URL         string `json:"url"`
		PcsRequired bool   `json:"pcsRequired"`
		Status      string `json:"status"`
	} `json:"webservices"`
	DomainToUse string `json:"domainToUse"`
}

func (a *accountInfo) requires2FA() bool {
	return a.DsInfo != nil && a.DsInfo.HsaVersion == 2 && a.HsaChallengeRequired
}

// apply records the account's dsid and iCloud Drive endpoints in st.
func (c *Client) apply(st *state, info *accountInfo) error {
	drivews, ok := info.Webservices["drivews"]
	if !ok || drivews.URL == "" {
		return errors.New("apiclient/real: account has no drivews service (is iCloud Drive enabled?)")
	}
	docws, ok := info.Webservices["docws"]
	if !ok || docws.URL == "" {
		return errors.New("apiclient/real: account has no docws service (is iCloud Drive enabled?)")
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if info.DsInfo != nil && len(info.DsInfo.Dsid) > 0 {
		st.DSID = strings.Trim(string(info.DsInfo.Dsid), `"`)
	}
	st.ServiceRoot = strings.TrimRight(drivews.URL, "/")
	st.DocumentRoot = strings.TrimRight(docws.URL, "/")
	st.PCSRequired = drivews.PcsRequired
	return nil
}

// Authenticate implements apiclient.Client with Apple's current web
// sign-in: authorize/signin bootstrap, federate, SRP-6a init/complete,
// then two-factor authentication when Apple asks for it (HTTP 409).
func (c *Client) Authenticate(ctx context.Context, appleID, password string) (apiclient.Session, *apiclient.TwoFactorChallenge, error) {
	st := &state{AppleID: strings.ToLower(strings.TrimSpace(appleID)), ClientID: newUUID()}

	frame := "auth-" + st.ClientID
	q := url.Values{
		"frame_id": {frame}, "language": {"en_US"}, "skVersion": {"7"}, "iframeId": {frame},
		"client_id": {appleWidgetKey}, "redirect_uri": {c.homeRoot}, "response_type": {"code"},
		"response_mode": {"web_message"}, "state": {frame}, "authVersion": {"latest"},
	}
	if _, _, err := c.do(ctx, st, request{method: http.MethodGet, url: c.authRoot + "/authorize/signin?" + q.Encode()}); err != nil {
		return apiclient.Session{}, nil, fmt.Errorf("apiclient/real: sign-in bootstrap: %w", err)
	}

	if _, _, err := c.do(ctx, st, request{
		method: http.MethodPost, url: c.authRoot + "/federate?isRememberMeEnabled=true",
		body: map[string]any{"accountName": st.AppleID, "rememberMe": true}, headers: c.authHeaders(st),
	}); err != nil {
		return apiclient.Session{}, nil, fmt.Errorf("apiclient/real: federate: %w", err)
	}

	srp, err := newSRPClient()
	if err != nil {
		return apiclient.Session{}, nil, err
	}
	_, raw, err := c.do(ctx, st, request{
		method: http.MethodPost, url: c.authRoot + "/signin/init", headers: c.authHeaders(st),
		body: map[string]any{
			"a":           base64.StdEncoding.EncodeToString(srp.publicValue()),
			"accountName": st.AppleID,
			"protocols":   []string{"s2k", "s2k_fo"},
		},
	})
	if err != nil {
		return apiclient.Session{}, nil, fmt.Errorf("apiclient/real: SRP init: %w", err)
	}
	var init struct {
		Iteration int    `json:"iteration"`
		Salt      string `json:"salt"`
		Protocol  string `json:"protocol"`
		B         string `json:"b"`
		C         string `json:"c"`
	}
	if err := json.Unmarshal(raw, &init); err != nil {
		return apiclient.Session{}, nil, fmt.Errorf("apiclient/real: decoding SRP init: %w", err)
	}
	salt, err := base64.StdEncoding.DecodeString(init.Salt)
	if err != nil {
		return apiclient.Session{}, nil, fmt.Errorf("apiclient/real: decoding SRP salt: %w", err)
	}
	serverB, err := base64.StdEncoding.DecodeString(init.B)
	if err != nil {
		return apiclient.Session{}, nil, fmt.Errorf("apiclient/real: decoding SRP B: %w", err)
	}
	if init.Iteration <= 0 || init.Protocol == "" || init.C == "" {
		return apiclient.Session{}, nil, errors.New("apiclient/real: incomplete SRP init response")
	}
	key, err := derivePassword(password, salt, init.Iteration, init.Protocol)
	if err != nil {
		return apiclient.Session{}, nil, err
	}
	if err := srp.processChallenge([]byte(st.AppleID), key, salt, serverB); err != nil {
		return apiclient.Session{}, nil, err
	}

	trustTokens := []string{}
	if st.TrustToken != "" {
		trustTokens = append(trustTokens, st.TrustToken)
	}
	resp, _, err := c.do(ctx, st, request{
		method: http.MethodPost, url: c.authRoot + "/signin/complete?isRememberMeEnabled=true",
		headers: c.authHeaders(st), okStatus: []int{http.StatusConflict, http.StatusPreconditionFailed},
		body: map[string]any{
			"accountName": st.AppleID,
			"m1":          base64.StdEncoding.EncodeToString(srp.M1),
			"m2":          base64.StdEncoding.EncodeToString(srp.M2),
			"c":           init.C,
			"rememberMe":  true,
			"trustTokens": trustTokens,
		},
	})
	if err != nil {
		if s := statusOf(err); s == http.StatusUnauthorized || s == http.StatusForbidden {
			return apiclient.Session{}, nil, fmt.Errorf("%w: Apple ID or password rejected", apiclient.ErrInvalidCredentials)
		}
		return apiclient.Session{}, nil, fmt.Errorf("apiclient/real: SRP completion: %w", err)
	}

	switch resp.StatusCode {
	case http.StatusConflict:
		ch, err := c.twoFactor(ctx, st)
		return apiclient.Session{}, ch, err
	case http.StatusPreconditionFailed:
		// Non-2FA accounts sometimes need an explicit repair step.
		if _, _, err := c.do(ctx, st, request{method: http.MethodPost, url: c.authRoot + "/repair/complete", body: map[string]any{}, headers: c.authHeaders(st)}); err != nil {
			return apiclient.Session{}, nil, fmt.Errorf("apiclient/real: repair/complete: %w", err)
		}
	}

	info, err := c.accountLogin(ctx, st)
	if err != nil {
		return apiclient.Session{}, nil, err
	}
	if info.requires2FA() {
		ch, err := c.twoFactor(ctx, st)
		return apiclient.Session{}, ch, err
	}
	s, err := c.finishLogin(ctx, st, info)
	return s, nil, err
}

// finishLogin records the account endpoints, obtains ADP cookies if
// needed, and makes st the live session.
func (c *Client) finishLogin(ctx context.Context, st *state, info *accountInfo) (apiclient.Session, error) {
	if err := c.apply(st, info); err != nil {
		return apiclient.Session{}, err
	}
	if err := c.ensurePCS(ctx, st); err != nil {
		return apiclient.Session{}, err
	}
	s := c.adopt(st)
	if c.onChange != nil {
		c.onChange(s)
	}
	return s, nil
}

// authStateResponse is GET /appleauth/auth after a 409; some accounts
// nest the fields under phoneNumberVerification.
type authStateResponse struct {
	TrustedPhoneNumbers []trustedPhone     `json:"trustedPhoneNumbers"`
	TrustedPhoneNumber  *trustedPhone      `json:"trustedPhoneNumber"`
	NoTrustedDevices    bool               `json:"noTrustedDevices"`
	PhoneVerification   *authStateResponse `json:"phoneNumberVerification"`
}

type trustedPhone struct {
	ID                 int    `json:"id"`
	NumberWithDialCode string `json:"numberWithDialCode"`
	PushMode           string `json:"pushMode"`
}

func (c *Client) authState(ctx context.Context, st *state) (phones []apiclient.TrustedPhone, noTrustedDevices bool) {
	_, raw, err := c.do(ctx, st, request{method: http.MethodGet, url: c.authRoot, headers: c.authHeaders(st)})
	if err != nil {
		return nil, false
	}
	var as authStateResponse
	if json.Unmarshal(raw, &as) != nil {
		return nil, false
	}
	if as.PhoneVerification != nil && len(as.TrustedPhoneNumbers) == 0 && as.TrustedPhoneNumber == nil {
		nested := *as.PhoneVerification
		nested.NoTrustedDevices = nested.NoTrustedDevices || as.NoTrustedDevices
		as = nested
	}
	list := as.TrustedPhoneNumbers
	if len(list) == 0 && as.TrustedPhoneNumber != nil {
		list = []trustedPhone{*as.TrustedPhoneNumber}
	}
	for _, p := range list {
		mode := p.PushMode
		if mode == "" {
			mode = "sms"
		}
		phones = append(phones, apiclient.TrustedPhone{ID: p.ID, Number: p.NumberWithDialCode, Mode: mode})
	}
	return phones, as.NoTrustedDevices
}

// twoFactor prepares the 2FA challenge: it asks Apple to push a code to
// trusted devices (needed since iOS 26.4) and exposes SMS as a fallback.
func (c *Client) twoFactor(ctx context.Context, st *state) (*apiclient.TwoFactorChallenge, error) {
	phones, noDevices := c.authState(ctx, st)
	if !noDevices {
		if _, _, err := c.do(ctx, st, request{method: http.MethodPut, url: c.authRoot + "/verify/trusteddevice/securitycode", headers: c.authHeaders(st)}); err != nil {
			c.logf("could not request a code on trusted devices (%v); use SMS instead", err)
		}
	}
	modeOf := func(id int) string {
		for _, p := range phones {
			if p.ID == id {
				return p.Mode
			}
		}
		return "sms"
	}
	return &apiclient.TwoFactorChallenge{
		Phones: phones,
		Submit: func(ctx context.Context, code string) (apiclient.Session, error) {
			return c.verifyCode(ctx, st, "/verify/trusteddevice/securitycode", map[string]any{
				"securityCode": map[string]string{"code": strings.TrimSpace(code)},
			})
		},
		RequestSMS: func(ctx context.Context, phoneID int) error {
			_, _, err := c.do(ctx, st, request{
				method: http.MethodPut, url: c.authRoot + "/verify/phone", headers: c.authHeaders(st),
				body: map[string]any{"phoneNumber": map[string]any{"id": phoneID}, "mode": modeOf(phoneID)},
			})
			if err != nil {
				return fmt.Errorf("apiclient/real: requesting SMS code: %w", err)
			}
			return nil
		},
		SubmitSMS: func(ctx context.Context, phoneID int, code string) (apiclient.Session, error) {
			return c.verifyCode(ctx, st, "/verify/phone/securitycode", map[string]any{
				"securityCode": map[string]string{"code": strings.TrimSpace(code)},
				"phoneNumber":  map[string]any{"id": phoneID},
				"mode":         modeOf(phoneID),
			})
		},
	}, nil
}

// verifyCode submits a 2FA code, trusts the browser session (yielding a
// long-lived trust token) and completes the iCloud login.
func (c *Client) verifyCode(ctx context.Context, st *state, path string, body map[string]any) (apiclient.Session, error) {
	resp, _, err := c.do(ctx, st, request{
		method: http.MethodPost, url: c.authRoot + path, headers: c.authHeaders(st), body: body,
		okStatus: []int{http.StatusConflict},
	})
	if err != nil {
		if s := statusOf(err); s == 400 || s == 401 || s == 403 {
			return apiclient.Session{}, fmt.Errorf("%w: verification code rejected", apiclient.ErrInvalidCredentials)
		}
		return apiclient.Session{}, fmt.Errorf("apiclient/real: verifying code: %w", err)
	}
	// Since mid-2026 idmsa answers an accepted code with 409 but still
	// issues a session token; a 409 without one is a rejection.
	if resp.StatusCode == http.StatusConflict && resp.Header.Get("X-Apple-Session-Token") == "" {
		return apiclient.Session{}, fmt.Errorf("%w: verification code rejected", apiclient.ErrInvalidCredentials)
	}
	if _, _, err := c.do(ctx, st, request{method: http.MethodGet, url: c.authRoot + "/2sv/trust", headers: c.authHeaders(st)}); err != nil {
		return apiclient.Session{}, fmt.Errorf("apiclient/real: trusting session: %w", err)
	}
	info, err := c.accountLogin(ctx, st)
	if err != nil {
		return apiclient.Session{}, err
	}
	return c.finishLogin(ctx, st, info)
}

// accountLogin exchanges the idmsa session token (plus trust token) for
// iCloud web cookies and the account's service endpoints.
func (c *Client) accountLogin(ctx context.Context, st *state) (*accountInfo, error) {
	c.mu.Lock()
	body := map[string]any{
		"accountCountryCode": st.AccountCountry,
		"dsWebAuthToken":     st.SessionToken,
		"extended_login":     true,
		"trustToken":         st.TrustToken,
	}
	c.mu.Unlock()
	resp, raw, err := c.do(ctx, st, request{
		method: http.MethodPost, url: c.setupRoot + "/accountLogin", body: body,
		headers: c.webHeaders(), okStatus: []int{http.StatusFound},
	})
	if err != nil {
		return nil, fmt.Errorf("apiclient/real: accountLogin: %w", err)
	}
	var info accountInfo
	if err := json.Unmarshal(raw, &info); err != nil {
		return nil, fmt.Errorf("apiclient/real: decoding accountLogin: %w", err)
	}
	if resp.StatusCode == http.StatusFound {
		return nil, fmt.Errorf("apiclient/real: account lives on %s, which iSync does not support yet", info.DomainToUse)
	}
	return &info, nil
}

// Refresh implements apiclient.Refresher: it re-validates the stored
// cookies, falling back to a token login, and returns the renewed session.
func (c *Client) Refresh(ctx context.Context, session apiclient.Session) (apiclient.Session, error) {
	st, err := c.use(session)
	if err != nil {
		return apiclient.Session{}, err
	}
	if err := c.refresh(ctx, st); err != nil {
		return apiclient.Session{}, err
	}
	return c.export(st), nil
}

func (c *Client) refresh(ctx context.Context, st *state) error {
	c.refreshMu.Lock()
	defer c.refreshMu.Unlock()

	c.mu.Lock()
	haveCookies := len(st.Cookies) > 0
	token := st.SessionToken
	c.mu.Unlock()

	if haveCookies {
		_, raw, err := c.do(ctx, st, request{method: http.MethodPost, url: c.setupRoot + "/validate", headers: c.webHeaders()})
		if err == nil {
			var info accountInfo
			if json.Unmarshal(raw, &info) == nil && len(info.Webservices) > 0 {
				if err := c.apply(st, &info); err != nil {
					return err
				}
			}
			if err := c.ensurePCS(ctx, st); err != nil {
				return err
			}
			c.export(st)
			return nil
		}
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if !errors.Is(err, apiclient.ErrSessionExpired) && !errors.Is(err, apiclient.ErrInvalidCredentials) {
			return err // network trouble: don't burn the token login
		}
	}

	if token == "" {
		return fmt.Errorf("%w: no session token stored; run `isync login`", apiclient.ErrSessionExpired)
	}
	info, err := c.accountLogin(ctx, st)
	if err != nil {
		if errors.Is(err, apiclient.ErrSessionExpired) || errors.Is(err, apiclient.ErrInvalidCredentials) {
			return fmt.Errorf("%w: Apple rejected the stored session; run `isync login`", apiclient.ErrSessionExpired)
		}
		return err
	}
	if info.requires2FA() {
		return fmt.Errorf("%w: Apple asks for two-factor authentication again; run `isync login`", apiclient.ErrSessionExpired)
	}
	if err := c.apply(st, info); err != nil {
		return err
	}
	if err := c.ensurePCS(ctx, st); err != nil {
		return err
	}
	c.export(st)
	return nil
}

// ensurePCS obtains the X-APPLE-WEBAUTH-PCS-Documents cookie that iCloud
// Drive needs when Advanced Data Protection is on. Apple may require the
// user to approve the request on a trusted device, so this polls.
func (c *Client) ensurePCS(ctx context.Context, st *state) error {
	const pcsCookie = "X-APPLE-WEBAUTH-PCS-Documents"
	c.mu.Lock()
	need := st.PCSRequired && !st.hasCookie(pcsCookie)
	c.mu.Unlock()
	if !need {
		return nil
	}
	c.logf("Advanced Data Protection is on: approve iCloud Drive web access on your iPhone/Mac if asked")
	for attempt := 0; attempt < c.pcsAttempts; attempt++ {
		_, raw, err := c.do(ctx, st, request{
			method: http.MethodPost, url: c.setupRoot + "/requestPCS", headers: c.webHeaders(),
			body: map[string]any{"appName": "iclouddrive", "derivedFromUserAction": true},
		})
		if err != nil {
			return fmt.Errorf("apiclient/real: requestPCS: %w", err)
		}
		var r struct {
			Status  string `json:"status"`
			Message string `json:"message"`
		}
		_ = json.Unmarshal(raw, &r)
		c.mu.Lock()
		got := st.hasCookie(pcsCookie)
		c.mu.Unlock()
		if r.Status == "success" && got {
			return nil
		}
		if r.Status == "success" {
			return errors.New("apiclient/real: requestPCS succeeded but Apple sent no PCS cookie")
		}
		c.logf("waiting for device approval (%s)", r.Message)
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(c.pcsInterval):
		}
	}
	return errors.New("apiclient/real: timed out waiting for Advanced Data Protection approval")
}
