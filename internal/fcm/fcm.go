package fcm

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net/http"
	"net/url"
	"sync/atomic"
	"time"

	"github.com/mithileshchellappan/pushboy/internal/model"
	"github.com/mithileshchellappan/pushboy/internal/providerhttp"
	"golang.org/x/oauth2"
	"golang.org/x/oauth2/google"
)

const (
	fcmScope            = "https://www.googleapis.com/auth/firebase.messaging"
	fcmEndpoint         = "https://fcm.googleapis.com/v1/projects/%s/messages:send"
	googleTokenEndpoint = "https://oauth2.googleapis.com/token"
	oauthTimeout        = 10 * time.Second
)

type Client struct {
	httpClients []*http.Client
	next        atomic.Uint32
	sem         chan struct{}
	projectID   string
	oauthGate   chan struct{}
	oauthToken  atomic.Pointer[oauth2.Token]
	loadToken   func(context.Context) (*oauth2.Token, error)
}

type FcmRequest struct {
	Message FcmMessage `json:"message"`
}

type FcmMessage struct {
	APNS         map[string]map[string]string `json:"apns,omitempty"`
	Token        string                       `json:"token,omitempty"`
	Notification *Notification                `json:"notification,omitempty"`
	Data         map[string]string            `json:"data,omitempty"`
	Android      *AndroidConfig               `json:"android,omitempty"`
}

type Notification struct {
	Title string `json:"title,omitempty"`
	Body  string `json:"body,omitempty"`
	Image string `json:"image,omitempty"`
}

type AndroidConfig struct {
	CollapseKey  string               `json:"collapse_key,omitempty"`
	Priority     string               `json:"priority,omitempty"`
	TTL          string               `json:"ttl,omitempty"`
	Notification *AndroidNotification `json:"notification,omitempty"`
}

type AndroidNotification struct {
	Sound       string `json:"sound,omitempty"`
	Tag         string `json:"tag,omitempty"`
	ClickAction string `json:"click_action,omitempty"`
}

func NewClientForProject(ctx context.Context, serviceAccountJSON []byte, projectID string, poolSize int, maxConcurrent int) (*Client, error) {
	return newClientForProject(ctx, serviceAccountJSON, projectID, poolSize, maxConcurrent, http.DefaultTransport)
}

func newClientForProject(ctx context.Context, serviceAccountJSON []byte, projectID string, poolSize, maxConcurrent int, tokenTransport http.RoundTripper) (*Client, error) {
	if projectID == "" {
		return nil, errors.New("missing FCM target project ID")
	}
	if _, err := google.CredentialsFromJSON(ctx, serviceAccountJSON, fcmScope); err != nil {
		return nil, errors.New("invalid FCM service account credentials")
	}
	credentials := bytes.Clone(serviceAccountJSON)
	client := newClient(projectID, poolSize, maxConcurrent)
	client.oauthGate = make(chan struct{}, 1)
	client.loadToken = func(ctx context.Context) (*oauth2.Token, error) {
		authClient := &http.Client{
			Transport:     oauthTransport{ctx: ctx, base: tokenTransport},
			CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
		}
		ctx = context.WithValue(ctx, oauth2.HTTPClient, authClient)
		creds, err := google.CredentialsFromJSON(ctx, credentials, fcmScope)
		if err != nil {
			return nil, err
		}
		return creds.TokenSource.Token()
	}

	return client, nil
}

func newClient(projectID string, poolSize, maxConcurrent int) *Client {
	if poolSize < 1 {
		poolSize = 1
	}
	if maxConcurrent < 1 {
		maxConcurrent = poolSize * 90
	}
	httpClients := make([]*http.Client, poolSize)
	for i := range httpClients {
		httpClients[i] = &http.Client{
			Timeout: 10 * time.Second,
			Transport: &http.Transport{
				Proxy:               http.ProxyFromEnvironment,
				ForceAttemptHTTP2:   true,
				MaxIdleConns:        100,
				MaxIdleConnsPerHost: 100,
				IdleConnTimeout:     90 * time.Second,
				TLSHandshakeTimeout: 10 * time.Second,
			},
		}
	}

	return &Client{
		httpClients: httpClients,
		sem:         make(chan struct{}, maxConcurrent),
		projectID:   projectID,
	}
}

func (c *Client) SendWithAdmission(ctx context.Context, token string, payload *model.NotificationPayload, admit model.ProviderAdmission) error {
	if payload == nil || token == "" {
		return model.ErrProviderFailed
	}
	if admit != nil && c.loadToken == nil {
		return model.ErrProviderAdmissionCheck
	}
	var message FcmMessage

	if !payload.Silent {
		notification := &Notification{
			Title: payload.Title,
			Body:  payload.Body,
		}
		if payload.ImageURL != "" {
			notification.Image = payload.ImageURL
		}
		message.Notification = notification
	}

	if len(payload.Data) > 0 {
		message.Data = payload.Data
	}

	if payload.Silent && len(payload.Data) == 0 {
		log.Printf("Warning: Silent notification sent without data payload")
	}

	android := &AndroidConfig{CollapseKey: payload.CollapseID, Priority: "HIGH"}
	if payload.Silent && payload.Priority == "high" {
		log.Printf("Warning: Silent notification requested with high priority - forcing NORMAL per FCM requirements")
	}
	if payload.Silent || payload.Priority == "normal" {
		android.Priority = "NORMAL"
	}
	if !payload.Silent && (payload.Sound != "" || payload.ThreadID != "" || payload.Category != "") {
		android.Notification = &AndroidNotification{
			Sound:       payload.Sound,
			Tag:         payload.ThreadID,
			ClickAction: payload.Category,
		}
	}
	message.Android = android

	message.Token = token
	err := c.sendMessageWithAdmission(ctx, message, admit, payload)
	if admit != nil {
		return model.SafeProviderError(err)
	}
	return err
}

func (c *Client) sendMessageWithAdmission(ctx context.Context, message FcmMessage, admit model.ProviderAdmission, payload *model.NotificationPayload) error {
	waiting := ctx
	var expiresAt *time.Time
	if payload != nil {
		expiresAt = payload.ExpiresAt
	}
	if expiresAt != nil {
		var cancel context.CancelFunc
		waiting, cancel = context.WithDeadlineCause(ctx, *expiresAt, model.ErrProviderAdmission)
		defer cancel()
	}
	var bearer *oauth2.Token
	for {
		if c.loadToken != nil {
			var err error
			bearer, err = c.accessToken(waiting, expiresAt)
			if err != nil {
				if waiting.Err() != nil {
					return context.Cause(waiting)
				}
				return err
			}
		}
		select {
		case c.sem <- struct{}{}:
		case <-waiting.Done():
			return context.Cause(waiting)
		}
		if bearer == nil || (bearer.Valid() && c.oauthToken.Load() == bearer) {
			break
		}
		<-c.sem
	}
	defer func() { <-c.sem }()
	if payload != nil {
		if payload.TTL > 0 {
			message.Android.TTL = fmt.Sprintf("%ds", payload.TTL)
		}
		token := message.Token
		message.Token = ""
		if expiresAt != nil {
			if err := admit.Check(ctx); err != nil {
				return err
			}
			admit = nil
			now := time.Now()
			expires := *expiresAt
			if !expires.After(now) {
				return model.ErrProviderAdmission
			}
			if payload.TTL > 0 {
				if ttl := now.Add(time.Duration(payload.TTL) * time.Second); ttl.Before(expires) {
					expires = ttl
				}
			}
			message.Android.TTL = fmt.Sprintf("%ds", min(2419200, int(expires.Sub(now)/time.Second)))
			message.APNS = map[string]map[string]string{"headers": {"apns-expiration": fmt.Sprint(expires.Unix())}}
		}
		content, err := json.Marshal(message)
		if err != nil || len(content) > 4096 {
			return model.ErrProviderFailed
		}
		message.Token = token
	}
	payloadBytes, err := json.Marshal(FcmRequest{Message: message})
	if err != nil {
		return model.ErrProviderFailed
	}
	req, err := http.NewRequestWithContext(ctx, "POST", fmt.Sprintf(fcmEndpoint, url.PathEscape(c.projectID)), bytes.NewReader(payloadBytes))
	if err != nil {
		return model.ErrProviderFailed
	}
	req.Header.Set("Content-Type", "application/json")
	if bearer != nil {
		bearer.SetAuthHeader(req)
	}
	client := c.httpClients[c.next.Add(1)%uint32(len(c.httpClients))]
	resp, _, err := providerhttp.Attempt(client, req, admit)
	if err != nil {
		return err
	}
	body := providerhttp.ReadResponseBody(resp.Body)
	if resp.StatusCode == http.StatusOK {
		return nil
	}
	if providerhttp.IsTransientRefusal(resp.StatusCode) {
		backoff := 10 * time.Second
		if resp.StatusCode == http.StatusTooManyRequests {
			backoff = time.Minute
		}
		return &model.ProviderRetryAfter{Time: providerhttp.RetryAfter(resp, time.Now()), Backoff: backoff}
	}
	err = parseFCMError(body, resp.StatusCode)
	if payload == nil && (errors.Is(err, model.ErrProviderMismatch) || errors.Is(err, model.ErrThirdPartyAuth)) {
		return model.ErrProviderFailed
	}
	if errors.Is(err, errBearerRejected) {
		if bearer != nil {
			c.evictBearer(bearer.AccessToken)
		}
		return model.ErrProviderUnavailable
	}
	return err
}

type oauthTransport struct {
	ctx  context.Context
	base http.RoundTripper
}

func (t oauthTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	return t.base.RoundTrip(req.WithContext(t.ctx))
}

func (c *Client) accessToken(ctx context.Context, expiresAt *time.Time) (*oauth2.Token, error) {
	if cached := c.oauthToken.Load(); cached.Valid() {
		return cached, nil
	}
	select {
	case c.oauthGate <- struct{}{}:
		defer func() { <-c.oauthGate }()
	case <-ctx.Done():
		return nil, ctx.Err()
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if cached := c.oauthToken.Load(); cached.Valid() {
		return cached, nil
	}
	if expiresAt != nil && !time.Now().Before(*expiresAt) {
		return nil, model.ErrProviderAdmission
	}
	ctx, cancel := context.WithTimeout(ctx, oauthTimeout)
	defer cancel()
	token, err := c.loadToken(ctx)
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}
	if err != nil {
		return nil, oauthExchangeError(err)
	}
	if !token.Valid() {
		return nil, model.ErrProviderUnavailable
	}
	c.oauthToken.Store(token)
	return token, nil
}

func oauthExchangeError(err error) error {
	var exchange *oauth2.RetrieveError
	if !errors.As(err, &exchange) || exchange.Response == nil || exchange.Response.StatusCode != http.StatusBadRequest {
		return model.ErrProviderUnavailable
	}
	req := exchange.Response.Request
	if req == nil || req.URL == nil || req.URL.String() != googleTokenEndpoint {
		return model.ErrProviderUnavailable
	}

	var problem struct {
		Code        string `json:"error"`
		Description string `json:"error_description"`
	}
	if json.Unmarshal(exchange.Body, &problem) != nil {
		return model.ErrProviderUnavailable
	}
	switch {
	case problem.Code == "invalid_grant" && problem.Description == "Invalid JWT Signature.",
		problem.Code == "disabled_client" && problem.Description == "The OAuth client was disabled.",
		problem.Code == "deleted_client":
		return model.ErrProviderAuthorization
	}
	return model.ErrProviderUnavailable
}

func (c *Client) evictBearer(rejected string) {
	for cached := c.oauthToken.Load(); cached != nil && cached.AccessToken == rejected; cached = c.oauthToken.Load() {
		if c.oauthToken.CompareAndSwap(cached, nil) {
			return
		}
	}
}

var errBearerRejected = errors.New("FCM bearer rejected")

type unregisteredTokenError struct{}

func (unregisteredTokenError) Error() string        { return "registration-token-not-registered" }
func (unregisteredTokenError) Is(target error) bool { return target == model.ErrProviderInvalidToken }

func parseFCMError(body []byte, status int) error {
	var response struct {
		Error struct {
			Status  string `json:"status"`
			Details []struct {
				Type      string `json:"@type"`
				ErrorCode string `json:"errorCode"`
			} `json:"details"`
		} `json:"error"`
	}
	if json.Unmarshal(body, &response) != nil {
		return model.ErrProviderFailed
	}
	for _, detail := range response.Error.Details {
		if detail.Type != "type.googleapis.com/google.firebase.fcm.v1.FcmError" {
			continue
		}
		switch detail.ErrorCode {
		case "UNREGISTERED":
			if status == http.StatusNotFound {
				return unregisteredTokenError{}
			}
		case "SENDER_ID_MISMATCH":
			if status == http.StatusForbidden {
				return model.ErrProviderMismatch
			}
			return model.ErrProviderFailed
		case "THIRD_PARTY_AUTH_ERROR":
			if status == http.StatusUnauthorized {
				return model.ErrThirdPartyAuth
			}
			return model.ErrProviderFailed
		}
	}
	if status == http.StatusUnauthorized && response.Error.Status == "UNAUTHENTICATED" {
		return errBearerRejected
	}
	if status == http.StatusForbidden && response.Error.Status == "PERMISSION_DENIED" {
		return model.ErrProviderAuthorization
	}
	return model.ErrProviderFailed
}
