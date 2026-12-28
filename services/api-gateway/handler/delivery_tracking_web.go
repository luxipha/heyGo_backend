package handler

import (
	"bytes"
	"context"
	"embed"
	"github.com/gin-gonic/gin"
	gatewayauth "github.com/luxipha/heyGo_backend/services/api-gateway/auth"
	"github.com/luxipha/heyGo_backend/shared/delivery"
	"github.com/luxipha/heyGo_backend/shared/httpmiddleware"
	"html/template"
	"io"
	"io/fs"
	"mime"
	"os"
	"path"
	"strings"
	"time"
)

//go:embed delivery_web
var deliveryWebFiles embed.FS
var deliveryWebPage = template.Must(template.ParseFS(deliveryWebFiles, "delivery_web/page.html"))

type deliveryStatusTracker interface {
	Track(context.Context, string) (map[string]any, error)
}

// shares, when given, serves interstate share codes (6–8 characters) on the
// same /t/{code} route; delivery tracking codes are 12 or 15.
func registerDeliveryTrackingWeb(public *gin.Engine, s deliveryStatusTracker, shares ...interstateShareFinder) {

	limiter := httpmiddleware.NewRateLimiter(10, time.Minute)
	guard := func(c *gin.Context) { c.Header("Cache-Control", "no-store"); limiter.Middleware(c) }
	public.GET("/delivery-tracking", guard, func(c *gin.Context) {
		token := c.GetHeader("Authorization")
		const prefix = "Bearer "
		if len(token) < len(prefix) || token[:len(prefix)] != prefix {
			deliveryResult(c, nil, &delivery.Problem{Status: 404, Code: "tracking_not_found"})
			return
		}
		v, e := s.Track(c.Request.Context(), token[len(prefix):])
		deliveryResult(c, v, e)
	})
	public.GET("/delivery-web/assets/*asset", func(c *gin.Context) {
		name := strings.TrimPrefix(c.Param("asset"), "/")
		if !fs.ValidPath(name) {
			c.Status(404)
			return
		}
		var data []byte
		var err error
		if strings.HasPrefix(name, "interstate/") {
			data, err = interstateWebFiles.ReadFile("interstate_web/assets/" + strings.TrimPrefix(name, "interstate/"))
		} else {
			data, err = deliveryWebFiles.ReadFile("delivery_web/" + name)
		}
		if err != nil || name == "page.html" {
			c.Status(404)
			return
		}
		content := mime.TypeByExtension(path.Ext(name))
		if strings.HasSuffix(name, ".mjs") {
			content = "text/javascript; charset=utf-8"
		}
		c.Header("Cache-Control", "public, max-age=3600")
		c.Header("X-Content-Type-Options", "nosniff")
		c.Data(200, content, data)
	})
	// iOS universal links: a shared https://heygo.ng/t/<code> link opens the
	// Rider app when installed (Associated Domains applinks:heygo.ng).
	public.GET("/.well-known/apple-app-site-association", func(c *gin.Context) {
		team := strings.TrimSpace(os.Getenv("HEYGO_IOS_TEAM_ID"))
		if team == "" {
			team = "G29CWV4R2C"
		}
		c.Header("Cache-Control", "public, max-age=3600")
		c.JSON(200, gin.H{"applinks": gin.H{"details": []gin.H{{
			"appIDs":     []string{team + ".ng.heygo.rider"},
			"components": []gin.H{{"/": "/t/*", "comment": "Delivery tracking and Interstate trip links"}},
		}}}})
	})
	public.GET("/t/:trackingCode", guard, func(c *gin.Context) {
		c.Header("Cache-Control", "no-store")
		c.Header("Referrer-Policy", "no-referrer")
		c.Header("X-Robots-Tag", "noindex, nofollow")
		c.Header("X-Content-Type-Options", "nosniff")
		c.Header("Content-Security-Policy", "default-src 'none'; script-src 'self'; style-src 'self'; font-src 'self'; img-src 'self' https://tile.openstreetmap.org; connect-src 'self'; base-uri 'none'; frame-ancestors 'none'; form-action 'self'")
		if code := c.Param("trackingCode"); len(shares) > 0 && shares[0] != nil && isInterstateShareCode(code) {
			renderInterstateShare(c, shares[0], code)
			return
		}
		value, err := s.Track(c.Request.Context(), c.Param("trackingCode"))
		status := 200
		message := "Verify your recipient phone to see your delivery."
		if err != nil {
			status = 503
			message = "Tracking is temporarily unavailable. Please try again shortly."
			if p, ok := err.(*delivery.Problem); ok && p.Status == 404 {
				status = 404
				message = "Check the tracking link with the sender. It may be incorrect or expired."
			}
		} else {
			stage, _ := value["stage"].(string)
			labels := map[string]string{"awaiting_payment": "Waiting for payment", "scheduled": "Delivery scheduled", "searching": "Finding a rider", "assigned": "Rider assigned", "collected": "Package collected", "returning": "Package returning to sender", "returned": "Package returned", "delivered": "Package delivered", "cancelled": "Delivery cancelled", "expired": "No rider found"}
			if label := labels[stage]; label != "" {
				message = label
			}
		}
		var body bytes.Buffer
		if err := deliveryWebPage.Execute(&body, struct {
			Code, Message string
			Available     bool
		}{c.Param("trackingCode"), message, status == 200}); err != nil {
			c.Status(503)
			return
		}
		c.Data(status, "text/html; charset=utf-8", body.Bytes())
	})
}

// The web uses the same OTP service and per-phone budgets as app sign-in.
// Only the intended recipient phone can initiate this scoped verification.
func registerDeliveryWebVerification(r *gin.Engine, s *delivery.Service, config PhoneAuthConfig) {
	sms := config.Sender
	if sms == nil {
		sms = &configuredKudiSMSSender{pool: s.Pool, key: config.ResendSecretKey}
	}
	auth := &phoneAuthAPI{pool: s.Pool, users: gatewayauth.NewPostgresUserStore(s.Pool), pepper: config.OTPPepper, smsSender: sms, deliveryKey: config.ResendSecretKey}
	limiter := httpmiddleware.NewRateLimiter(10, time.Minute)
	r.POST("/t/:trackingCode/otp", limiter.Middleware, deliveryWebOTPHandler(s.CheckTrackingRecipientPhone, auth.requestOTP))
}

func deliveryWebOTPHandler(check func(context.Context, string, string) error, request gin.HandlerFunc) gin.HandlerFunc {
	return func(c *gin.Context) {
		c.Header("Cache-Control", "no-store")
		var body struct {
			Phone string `json:"phone"`
		}
		if !deliveryBody(c, &body) {
			return
		}
		phone, ok := normalizePhone(body.Phone)
		if !ok {
			driverError(c, 400, "invalid_phone", "Enter a valid recipient phone number.")
			return
		}
		if err := check(c.Request.Context(), c.Param("trackingCode"), phone); err != nil {
			deliveryResult(c, nil, err)
			return
		}
		// Reset the already validated JSON for the existing handler. No OTP logic,
		// account PIN check, resend limit or provider behaviour is duplicated here.
		encoded := []byte(`{"phone":"` + phone + `"}`)
		c.Request.Body = io.NopCloser(bytes.NewReader(encoded))
		c.Request.ContentLength = int64(len(encoded))
		request(c)
	}
}
