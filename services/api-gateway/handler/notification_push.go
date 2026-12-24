package handler

import (
	"context"
	"crypto"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/luxipha/heyGo_backend/shared/observe/logs"
	"golang.org/x/oauth2"
	"golang.org/x/oauth2/google"
)

const fcmScope = "https://www.googleapis.com/auth/firebase.messaging"
const fcmTokenGrant = "urn:ietf:params:oauth:grant-type:jwt-bearer"

type firebaseServiceAccount struct {
	ProjectID   string `json:"project_id"`
	ClientEmail string `json:"client_email"`
	PrivateKey  string `json:"private_key"`
	TokenURI    string `json:"token_uri"`
}

type fcmSender struct {
	tokenSource  oauth2.TokenSource
	account      firebaseServiceAccount
	projectID    string
	privateKey   *rsa.PrivateKey
	tokenURL     string
	apiBaseURL   string
	client       *http.Client
	mu           sync.Mutex
	token        string
	tokenExpires time.Time
}

type fcmMessage struct {
	Token        string `json:"token"`
	Notification struct {
		Title string `json:"title"`
		Body  string `json:"body"`
	} `json:"notification"`
	Data    map[string]string `json:"data"`
	Android map[string]any    `json:"android,omitempty"`
}

var errFCMUnregistered = errors.New("fcm token is unregistered")

func newFCMSenderFromEnv() (*fcmSender, error) {
	path := strings.TrimSpace(os.Getenv("FCM_SERVICE_ACCOUNT_FILE"))
	if path == "" {
		project := strings.TrimSpace(os.Getenv("FCM_PROJECT_ID"))
		if strings.TrimSpace(os.Getenv("FCM_AUTH_MODE")) != "adc" || project == "" {
			return nil, errors.New("FCM requires a service account file or explicit ADC mode and project")
		}
		authContext := context.WithValue(context.Background(), oauth2.HTTPClient, &http.Client{Timeout: 12 * time.Second})
		source, err := google.DefaultTokenSource(authContext, fcmScope)
		if err != nil {
			return nil, errors.New("FCM default credentials are unavailable")
		}
		return &fcmSender{projectID: project, tokenSource: oauth2.ReuseTokenSource(nil, source), apiBaseURL: "https://fcm.googleapis.com/v1", client: &http.Client{Timeout: 12 * time.Second}}, nil
	}
	contents, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("read FCM service account file: %w", err)
	}
	var account firebaseServiceAccount
	if err := json.Unmarshal(contents, &account); err != nil {
		return nil, fmt.Errorf("parse FCM service account file: %w", err)
	}
	block, _ := pem.Decode([]byte(account.PrivateKey))
	if block == nil {
		return nil, errors.New("FCM service account private key is invalid")
	}
	var key *rsa.PrivateKey
	if parsed, err := x509.ParsePKCS8PrivateKey(block.Bytes); err == nil {
		var ok bool
		key, ok = parsed.(*rsa.PrivateKey)
		if !ok {
			return nil, errors.New("FCM service account key is not RSA")
		}
	} else if key, err = x509.ParsePKCS1PrivateKey(block.Bytes); err != nil {
		return nil, errors.New("FCM service account private key is invalid")
	}
	if account.ProjectID == "" || account.ClientEmail == "" || account.TokenURI == "" {
		return nil, errors.New("FCM service account is missing project_id, client_email, or token_uri")
	}
	projectID := strings.TrimSpace(os.Getenv("FCM_PROJECT_ID"))
	if projectID == "" {
		projectID = account.ProjectID
	}
	return &fcmSender{account: account, projectID: projectID, privateKey: key, tokenURL: account.TokenURI, apiBaseURL: "https://fcm.googleapis.com/v1", client: &http.Client{Timeout: 12 * time.Second}}, nil
}

func (s *fcmSender) accessToken(ctx context.Context) (string, error) {
	if err := ctx.Err(); err != nil {
		return "", err
	}
	if s.tokenSource != nil {
		token, err := s.tokenSource.Token()
		if err != nil || token == nil || token.AccessToken == "" {
			return "", errors.New("FCM default credential token is unavailable")
		}
		return token.AccessToken, nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.token != "" && time.Until(s.tokenExpires) > time.Minute {
		return s.token, nil
	}
	now := time.Now().UTC()
	header, _ := json.Marshal(map[string]string{"alg": "RS256", "typ": "JWT"})
	claims, _ := json.Marshal(map[string]any{"iss": s.account.ClientEmail, "scope": fcmScope, "aud": s.tokenURL, "iat": now.Unix(), "exp": now.Add(time.Hour).Unix()})
	unsigned := base64.RawURLEncoding.EncodeToString(header) + "." + base64.RawURLEncoding.EncodeToString(claims)
	hash := sha256.Sum256([]byte(unsigned))
	signature, err := rsa.SignPKCS1v15(rand.Reader, s.privateKey, crypto.SHA256, hash[:])
	if err != nil {
		return "", fmt.Errorf("sign FCM service assertion: %w", err)
	}
	assertion := unsigned + "." + base64.RawURLEncoding.EncodeToString(signature)
	form := url.Values{"grant_type": {fcmTokenGrant}, "assertion": {assertion}}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, s.tokenURL, strings.NewReader(form.Encode()))
	if err != nil {
		return "", err
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	response, err := s.client.Do(req)
	if err != nil {
		return "", fmt.Errorf("get FCM access token: %w", err)
	}
	defer response.Body.Close()
	var tokenResponse struct {
		AccessToken string `json:"access_token"`
		ExpiresIn   int64  `json:"expires_in"`
	}
	if response.StatusCode < 200 || response.StatusCode >= 300 {
		return "", fmt.Errorf("FCM OAuth token endpoint returned HTTP %d", response.StatusCode)
	}
	if err := json.NewDecoder(io.LimitReader(response.Body, 1<<20)).Decode(&tokenResponse); err != nil || tokenResponse.AccessToken == "" {
		return "", errors.New("FCM OAuth token response is invalid")
	}
	if tokenResponse.ExpiresIn < 120 {
		tokenResponse.ExpiresIn = 3600
	}
	s.token = tokenResponse.AccessToken
	s.tokenExpires = now.Add(time.Duration(tokenResponse.ExpiresIn) * time.Second)
	return s.token, nil
}

func (s *fcmSender) send(ctx context.Context, token, title, body, notificationID, notificationType string) error {
	return s.sendWithData(ctx, token, title, body, map[string]string{"notification_id": notificationID, "notification_type": notificationType})
}
func (s *fcmSender) sendWithData(ctx context.Context, token, title, body string, data map[string]string) error {
	accessToken, err := s.accessToken(ctx)
	if err != nil {
		return err
	}
	message := fcmMessage{Token: token, Data: data}
	if channel := data["notification_channel_id"]; channel == "heygo_driver_alerts_v1" || channel == "heygo_driver_vibrate_v1" || channel == "heygo_driver_silent_v1" {
		message.Android = map[string]any{"priority": "high", "notification": map[string]any{"channel_id": channel}}
	}
	message.Notification.Title, message.Notification.Body = title, body
	return s.post(ctx, accessToken, message)
}

// sendWebData sends a data-only web push. The Heroes service worker shows it, so the
// notification looks the same whether or not the app is open. ttl drops stale messages.
func (s *fcmSender) sendWebData(ctx context.Context, token string, data map[string]string, ttl time.Duration) error {
	accessToken, err := s.accessToken(ctx)
	if err != nil {
		return err
	}
	return s.post(ctx, accessToken, map[string]any{"token": token, "data": data,
		"webpush": map[string]any{"headers": map[string]string{"Urgency": "high", "TTL": fmt.Sprint(int(ttl.Seconds()))}}})
}

func (s *fcmSender) post(ctx context.Context, accessToken string, message any) error {
	payload, err := json.Marshal(map[string]any{"message": message})
	if err != nil {
		return err
	}
	endpoint := strings.TrimRight(s.apiBaseURL, "/") + "/projects/" + url.PathEscape(s.projectID) + "/messages:send"
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, strings.NewReader(string(payload)))
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+accessToken)
	req.Header.Set("Content-Type", "application/json")
	response, err := s.client.Do(req)
	if err != nil {
		return fmt.Errorf("send FCM message: %w", err)
	}
	defer response.Body.Close()
	responseBody, _ := io.ReadAll(io.LimitReader(response.Body, 1<<20))
	if response.StatusCode >= 200 && response.StatusCode < 300 {
		return nil
	}
	if response.StatusCode == http.StatusNotFound || strings.Contains(string(responseBody), `"UNREGISTERED"`) {
		return errFCMUnregistered
	}
	return fmt.Errorf("FCM send returned HTTP %d", response.StatusCode)
}

type pendingPushDelivery struct {
	Audience       string
	ID             int64
	NotificationID string
	DeviceID       string
	Token          string
	Title          string
	Body           string
	Type           string
	Data           json.RawMessage
	Attempts       int
}

func StartNotificationPushJobs(ctx context.Context, pool *pgxpool.Pool) {
	if !fcmConfigured() {
		logs.L().Infow("FCM push delivery is disabled; inbox and live socket notifications remain active")
		return
	}
	sender, err := newFCMSenderFromEnv()
	if err != nil {
		logs.L().Errorw("FCM push delivery is disabled because its service account configuration is invalid", "error", err)
		return
	}
	go runNotificationPushWorker(ctx, pool, sender)
}

// RunNotificationPushJobsOnce performs a bounded delivery pass for a
// request-driven Cloud Run instance. Missing FCM configuration intentionally
// leaves push delivery disabled without failing the scheduler request.
func RunNotificationPushJobsOnce(ctx context.Context, pool *pgxpool.Pool, limit int) error {
	if !fcmConfigured() || limit <= 0 {
		return nil
	}
	sender, err := newFCMSenderFromEnv()
	if err != nil {
		return fmt.Errorf("initialize FCM sender: %w", err)
	}
	for i := range min(limit, 100) {
		job, err := claimAnyPushDelivery(ctx, pool, i)
		if err != nil {
			return fmt.Errorf("claim FCM delivery: %w", err)
		}
		if job == nil {
			return nil
		}
		sendErr := sendClaimedPush(ctx, pool, sender, *job)
		finishPushDelivery(ctx, pool, *job, sendErr)
	}
	return nil
}

func runNotificationPushWorker(ctx context.Context, pool *pgxpool.Pool, sender *fcmSender) {
	runNotificationPushWorkerWithClaim(ctx, pool, sender, claimAnyPushDelivery)
}

// The claim boundary lets device QA exercise polling and delivery without
// making unrelated queued notifications eligible for an outbound send.
func runNotificationPushWorkerWithClaim(ctx context.Context, pool *pgxpool.Pool, sender *fcmSender, claim func(context.Context, *pgxpool.Pool, int) (*pendingPushDelivery, error)) {
	ticker := time.NewTicker(time.Second)
	defer ticker.Stop()
	turn := 0
	for {
		for {
			job, err := claim(ctx, pool, turn)
			turn = (turn + 1) % 6
			if err != nil {
				logs.L().Warnw("failed to claim FCM delivery job", "error", err)
				break
			}
			if job == nil {
				break
			}
			err = sendClaimedPush(ctx, pool, sender, *job)
			if err != nil {
				logs.L().Warnw("FCM notification delivery failed", "deliveryID", job.ID, "attempt", job.Attempts, "error", err)
			}
			finishPushDelivery(ctx, pool, *job, err)
		}
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

func claimPushDelivery(ctx context.Context, pool *pgxpool.Pool) (*pendingPushDelivery, error) {
	return claimPushDeliveryForDriver(ctx, pool, "")
}

func claimPushDeliveryForDriver(ctx context.Context, pool *pgxpool.Pool, driverID string) (*pendingPushDelivery, error) {
	tx, err := pool.Begin(ctx)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback(ctx)
	var job pendingPushDelivery
	err = tx.QueryRow(ctx, `WITH candidate AS (
		SELECT p.id FROM driver_notification_push_deliveries p
 JOIN driver_notifications notification ON notification.id=p.notification_id
		WHERE ($1::UUID IS NULL OR EXISTS(SELECT 1 FROM driver_devices owner_device WHERE owner_device.id=p.device_id AND owner_device.driver_id=$1::UUID))
		AND driver_notification_allowed(notification.driver_id,notification.type) AND (notification.type<>'document_expiry' OR driver_document_reminder_current(notification.data))
		AND ((p.status='pending' AND p.next_attempt_at<=NOW()) OR (p.status='processing' AND p.lease_until<NOW()))
		ORDER BY p.id LIMIT 1 FOR UPDATE OF p SKIP LOCKED
	), claimed AS (
		UPDATE driver_notification_push_deliveries p SET status='processing',attempts=p.attempts+1,lease_until=NOW()+INTERVAL '1 minute'
		FROM candidate c WHERE p.id=c.id RETURNING p.id,p.notification_id,p.device_id,p.attempts
	)
	SELECT c.id::BIGINT,c.notification_id::TEXT,c.device_id::TEXT,d.push_token,n.title,n.message,n.type,n.data,c.attempts
	FROM claimed c JOIN driver_devices d ON d.id=c.device_id JOIN driver_notifications n ON n.id=c.notification_id`, nullableNotificationDriverID(driverID)).Scan(&job.ID, &job.NotificationID, &job.DeviceID, &job.Token, &job.Title, &job.Body, &job.Type, &job.Data, &job.Attempts)
	if errors.Is(err, pgx.ErrNoRows) {
		_ = tx.Commit(ctx)
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if err := tx.Commit(ctx); err != nil {
		return nil, err
	}
	return &job, nil
}

func nullableNotificationDriverID(driverID string) any {
	if strings.TrimSpace(driverID) == "" {
		return nil
	}
	return driverID
}

func finishPushDelivery(ctx context.Context, pool *pgxpool.Pool, job pendingPushDelivery, sendErr error) {
	if job.Audience == "admin" {
		finishAdminPushDelivery(ctx, pool, job, sendErr)
		return
	}
	if job.Audience == "hero" {
		finishHeroPushDelivery(ctx, pool, job, sendErr)
		return
	}
	if job.Audience == "rider" {
		if !riderPushStillAllowed(ctx, pool, job) {
			return
		}
		finishRiderPushDelivery(ctx, pool, job, sendErr)
		return
	}
	if !driverPushStillAllowed(ctx, pool, job) {
		return
	}
	if sendErr == nil {
		_, _ = pool.Exec(ctx, `UPDATE driver_notification_push_deliveries SET status='sent',sent_at=NOW(),lease_until=NULL,last_error='' WHERE id=$1 AND status='processing' AND attempts=$2`, job.ID, job.Attempts)
		return
	}
	if errors.Is(sendErr, errFCMUnregistered) {
		_, _ = pool.Exec(ctx, `DELETE FROM driver_devices WHERE id=$1::UUID`, job.DeviceID)
		_, _ = pool.Exec(ctx, `UPDATE driver_notification_push_deliveries SET status='dead',lease_until=NULL,last_error='unregistered_device' WHERE id=$1 AND status='processing' AND attempts=$2`, job.ID, job.Attempts)
		return
	}
	if job.Attempts >= 8 {
		_, _ = pool.Exec(ctx, `UPDATE driver_notification_push_deliveries SET status='dead',lease_until=NULL,last_error='provider_delivery_failed' WHERE id=$1 AND status='processing' AND attempts=$2`, job.ID, job.Attempts)
		return
	}
	delay := time.Second * time.Duration(1<<min(job.Attempts, 10))
	_, _ = pool.Exec(ctx, `UPDATE driver_notification_push_deliveries SET status='pending',lease_until=NULL,next_attempt_at=NOW()+$2::INTERVAL,last_error='provider_delivery_failed' WHERE id=$1 AND status='processing' AND attempts=$3`, job.ID, delay.String(), job.Attempts)
}

func driverPushStillAllowed(ctx context.Context, pool *pgxpool.Pool, job pendingPushDelivery) bool {
	var allowed bool
	err := pool.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM driver_notification_push_deliveries p JOIN driver_notifications n ON n.id=p.notification_id JOIN driver_devices d ON d.id=p.device_id WHERE p.id=$1 AND p.status='processing' AND p.attempts=$2 AND d.push_token=$3 AND d.revoked_at IS NULL AND driver_notification_allowed(n.driver_id,n.type) AND (n.type<>'document_expiry' OR driver_document_reminder_current(n.data)))`, job.ID, job.Attempts, job.Token).Scan(&allowed)
	return err == nil && allowed
}
