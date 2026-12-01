package handler

import (
	"encoding/json"
	"errors"
	"github.com/gin-gonic/gin"
	"github.com/jackc/pgx/v5/pgxpool"
	gatewayauth "github.com/luxipha/heyGo_backend/services/api-gateway/auth"
	triprepo "github.com/luxipha/heyGo_backend/services/trip-service/repo"
	"github.com/luxipha/heyGo_backend/shared/delivery"
	"github.com/luxipha/heyGo_backend/shared/geo"
	"github.com/luxipha/heyGo_backend/shared/storage"
	"io"
	"net/http"
)

func deliveryResult(c *gin.Context, v any, e error) {
	c.Header("Cache-Control", "no-store")
	if e != nil {
		var p *delivery.Problem
		if errors.As(e, &p) {
			message := "This delivery action is unavailable. Refresh the delivery and try again."
			switch p.Status {
			case 400:
				message = "Check the delivery details and try again."
			case 404:
				message = "Delivery was not found."
			case 409:
				message = "This delivery has changed. Refresh it before trying again."
			case 429:
				message = "Please wait before trying again."
			}
			switch p.Code {
			case "delivery_code_incorrect":
				message = "That code does not match. Ask for the current code."
			case "delivery_code_locked":
				message = "Too many code attempts. Ask the sender or recipient to reset the code."
			case "delivery_cannot_cancel_after_collection":
				message = "This package has been collected. Contact support for help."
			case "delivery_pricing_unavailable":
				message = "Delivery pricing is unavailable in this area."
			case "delivery_outside_local_market":
				message = "Both addresses must be in the same supported local area."
			case "delivery_collection_confirmation_required":
				message = "Confirm the exact delivery payment collected before finishing."
			case "delivery_payment_not_verified":
				message = "The delivery payment has not been verified yet."
			}
			driverError(c, p.Status, p.Code, message)
			return
		}
		driverError(c, 503, "delivery_unavailable", "Delivery is temporarily unavailable. Refresh its status before trying again.")
		return
	}
	heroData(c, v)
}
func deliveryBody(c *gin.Context, v any) bool {
	c.Request.Body = http.MaxBytesReader(c.Writer, c.Request.Body, 16384)
	d := json.NewDecoder(c.Request.Body)
	d.DisallowUnknownFields()
	if d.Decode(v) != nil || d.Decode(new(any)) != io.EOF {
		driverError(c, 400, "invalid_delivery_request", "Supply one supported delivery request.")
		return false
	}
	return true
}
func deliveryActor(c *gin.Context) string { u, _ := gatewayauth.CurrentUser(c); return u.ID }
func registerDeliveryRoutes(public *gin.Engine, authenticated *gin.RouterGroup, pool *pgxpool.Pool, files storage.ObjectStore, config PhoneAuthConfig) {
	if pool == nil {
		return
	}
	sms := config.Sender
	if sms == nil {
		sms = &configuredDeliverySMS{pool: pool, key: config.ResendSecretKey}
	}
	s := &delivery.Service{Pool: pool, Routes: geo.DatabaseRoutes{Pool: pool}, Files: files, Key: config.ResendSecretKey, SMS: sms}
	public.GET("/delivery-tracking", func(c *gin.Context) {
		token := c.GetHeader("Authorization")
		const prefix = "Bearer "
		if len(token) < len(prefix) || token[:len(prefix)] != prefix {
			deliveryResult(c, nil, &delivery.Problem{Status: 404, Code: "tracking_not_found"})
			return
		}
		v, e := s.Track(c.Request.Context(), token[len(prefix):])
		deliveryResult(c, v, e)
	})
	r := authenticated.Group("/rider/deliveries", gatewayauth.RequireRole("rider"))
	r.POST("/package-uploads", func(c *gin.Context) {
		var b delivery.UploadRequest
		if !deliveryBody(c, &b) {
			return
		}
		v, e := s.ReservePackagePhoto(c.Request.Context(), deliveryActor(c), b)
		deliveryResult(c, v, e)
	})
	r.GET("/:deliveryID/package-photo", func(c *gin.Context) {
		v, e := s.PackagePhoto(c.Request.Context(), deliveryActor(c), c.Param("deliveryID"))
		deliveryResult(c, v, e)
	})
	r.POST("/quotes", func(c *gin.Context) {
		var b delivery.Draft
		if !deliveryBody(c, &b) {
			return
		}
		v, e := s.Quote(c.Request.Context(), deliveryActor(c), b)
		deliveryResult(c, v, e)
	})
	r.POST("", func(c *gin.Context) {
		var b struct {
			QuoteID string `json:"quoteId"`
		}
		if !deliveryBody(c, &b) {
			return
		}
		id, e := s.Book(c.Request.Context(), deliveryActor(c), b.QuoteID)
		if e != nil {
			deliveryResult(c, nil, e)
			return
		}
		v, e := s.Get(c.Request.Context(), deliveryActor(c), id)
		deliveryResult(c, v, e)
	})
	r.GET("", func(c *gin.Context) {
		v, e := s.ListBefore(c.Request.Context(), deliveryActor(c), false, c.Query("before"))
		deliveryResult(c, v, e)
	})
	r.GET("/:deliveryID", func(c *gin.Context) {
		v, e := s.Get(c.Request.Context(), deliveryActor(c), c.Param("deliveryID"))
		deliveryResult(c, v, e)
	})
	act := func(c *gin.Context) {
		var b delivery.Action
		if !deliveryBody(c, &b) {
			return
		}
		id := c.Param("deliveryID")
		e := s.Act(c.Request.Context(), deliveryActor(c), id, b)
		if e != nil {
			deliveryResult(c, nil, e)
			return
		}
		v, e := s.Get(c.Request.Context(), deliveryActor(c), id)
		deliveryResult(c, v, e)
	}
	r.POST("/:deliveryID/actions", act)
	r.PUT("/:deliveryID/details", func(c *gin.Context) {
		var b delivery.Change
		if !deliveryBody(c, &b) {
			return
		}
		e := s.Change(c.Request.Context(), deliveryActor(c), c.Param("deliveryID"), b)
		deliveryResult(c, gin.H{"saved": e == nil}, e)
	})
	r.POST("/:deliveryID/rating", func(c *gin.Context) {
		var b struct {
			Rating  int    `json:"rating"`
			Comment string `json:"comment"`
		}
		if !deliveryBody(c, &b) {
			return
		}
		if _, e := s.Get(c.Request.Context(), deliveryActor(c), c.Param("deliveryID")); e != nil {
			deliveryResult(c, nil, e)
			return
		}
		_, _, e := triprepo.NewPostgresRepository(pool).Rate(c.Request.Context(), c.Param("deliveryID"), deliveryActor(c), b.Rating, nil, b.Comment)
		deliveryResult(c, gin.H{"saved": e == nil}, e)
	})

	for _, action := range []string{"checkout", "refresh"} {
		name := action
		r.POST("/:deliveryID/payment/"+name, func(c *gin.Context) {
			id := c.Param("deliveryID")
			if _, e := s.Get(c.Request.Context(), deliveryActor(c), id); e != nil {
				deliveryResult(c, nil, e)
				return
			}
			var b struct {
				Confirmed bool `json:"confirmed"`
			}
			if !deliveryBody(c, &b) {
				return
			}
			if name == "checkout" && !b.Confirmed {
				driverError(c, 400, "confirmation_required", "Confirm this delivery payment.")
				return
			}
			var out struct {
				Data map[string]any `json:"data"`
			}
			e := paymentInternalRequest(c.Request.Context(), "/internal/delivery-payments/"+name, gin.H{"tripId": id, "riderId": deliveryActor(c)}, &out)
			deliveryResult(c, out.Data, e)
		})
	}
	r.PUT("/:deliveryID/refund-destination", func(c *gin.Context) {
		var b struct {
			AccountNumber string `json:"accountNumber"`
			BankCode      string `json:"bankCode"`
		}
		if !deliveryBody(c, &b) {
			return
		}
		id := c.Param("deliveryID")
		if _, e := s.Get(c.Request.Context(), deliveryActor(c), id); e != nil {
			deliveryResult(c, nil, e)
			return
		}
		name, e := verifyRefundBank(c.Request.Context(), b.AccountNumber, b.BankCode)
		if e != nil {
			deliveryResult(c, nil, e)
			return
		}
		e = s.SaveRefundDestination(c.Request.Context(), deliveryActor(c), id, b.AccountNumber, b.BankCode, name)
		deliveryResult(c, gin.H{"verified": e == nil, "accountName": name}, e)
	})
	// A recipient uses normal verified-phone authentication, including web sign-in;
	// a tracking link alone never grants access to a handover code.
	authenticated.POST("/deliveries/:deliveryID/codes/reset", func(c *gin.Context) {
		var b struct {
			Phase            string `json:"phase"`
			RequestID        string `json:"requestId"`
			ExpectedRevision int64  `json:"expectedRevision"`
		}
		if !deliveryBody(c, &b) {
			return
		}
		e := s.ResetCode(c.Request.Context(), deliveryActor(c), c.Param("deliveryID"), b.Phase, b.RequestID, b.ExpectedRevision)
		deliveryResult(c, gin.H{"reset": e == nil, "smsSent": false}, e)
	})
	authenticated.POST("/deliveries/:deliveryID/codes", func(c *gin.Context) {
		var b struct {
			Phase string `json:"phase"`
		}
		if !deliveryBody(c, &b) {
			return
		}
		e := s.RequestCode(c.Request.Context(), deliveryActor(c), c.Param("deliveryID"), b.Phase)
		deliveryResult(c, gin.H{"providerAccepted": e == nil}, e)
	})
	authenticated.GET("/recipient/deliveries/:deliveryID", func(c *gin.Context) {
		v, e := s.Recipient(c.Request.Context(), deliveryActor(c), c.Param("deliveryID"))
		deliveryResult(c, v, e)
	})
	authenticated.POST("/recipient/deliveries/:deliveryID/requests", func(c *gin.Context) {
		var b delivery.RecipientRequest
		if !deliveryBody(c, &b) {
			return
		}
		e := s.RecipientRequest(c.Request.Context(), deliveryActor(c), c.Param("deliveryID"), b)
		deliveryResult(c, gin.H{"recorded": e == nil, "applied": false}, e)
	})
	authenticated.GET("/deliveries/:deliveryID/proofs/:uploadID", func(c *gin.Context) {
		v, e := s.Proof(c.Request.Context(), deliveryActor(c), c.Param("deliveryID"), c.Param("uploadID"))
		deliveryResult(c, v, e)
	})
	d := authenticated.Group("/driver/deliveries", gatewayauth.RequireRole("driver"))
	d.GET("", func(c *gin.Context) {
		v, e := s.ListBefore(c.Request.Context(), deliveryActor(c), true, c.Query("before"))
		deliveryResult(c, v, e)
	})
	d.GET("/:deliveryID", func(c *gin.Context) {
		v, e := s.Get(c.Request.Context(), deliveryActor(c), c.Param("deliveryID"))
		deliveryResult(c, v, e)
	})
	d.POST("/:deliveryID/actions", act)
	d.GET("/:deliveryID/package-photo", func(c *gin.Context) {
		v, e := s.PackagePhoto(c.Request.Context(), deliveryActor(c), c.Param("deliveryID"))
		deliveryResult(c, v, e)
	})

	d.POST("/:deliveryID/release-claim", func(c *gin.Context) {
		var b struct {
			ExpectedRevision int64 `json:"expectedRevision"`
		}
		if !deliveryBody(c, &b) {
			return
		}
		e := s.ReleaseClaim(c.Request.Context(), deliveryActor(c), c.Param("deliveryID"), b.ExpectedRevision)
		deliveryResult(c, gin.H{"released": e == nil}, e)
	})

	d.POST("/:deliveryID/uploads", func(c *gin.Context) {
		var b delivery.UploadRequest
		if !deliveryBody(c, &b) {
			return
		}
		v, e := s.ReserveUpload(c.Request.Context(), deliveryActor(c), c.Param("deliveryID"), b)
		deliveryResult(c, v, e)
	})
	d.GET("/routes", func(c *gin.Context) {
		v, e := s.RoutesForDriver(c.Request.Context(), deliveryActor(c))
		deliveryResult(c, v, e)
	})
	d.DELETE("/routes/:routeID", func(c *gin.Context) {
		var b struct {
			ExpectedRevision int64 `json:"expectedRevision"`
		}
		if !deliveryBody(c, &b) {
			return
		}
		e := s.CancelRoute(c.Request.Context(), deliveryActor(c), c.Param("routeID"), b.ExpectedRevision)
		deliveryResult(c, gin.H{"cancelled": e == nil}, e)
	})
	d.POST("/routes", func(c *gin.Context) {
		var b delivery.PlannedRoute
		if !deliveryBody(c, &b) {
			return
		}
		v, e := s.PlanRoute(c.Request.Context(), deliveryActor(c), b)
		deliveryResult(c, gin.H{"id": v}, e)
	})
	d.GET("/scheduled", func(c *gin.Context) {
		v, e := s.AvailableScheduled(c.Request.Context(), deliveryActor(c), c.Query("routeId"))
		deliveryResult(c, v, e)
	})
	d.POST("/:deliveryID/claim", func(c *gin.Context) {
		var b struct {
			RouteID          string `json:"routeId"`
			ExpectedRevision int64  `json:"expectedRevision"`
		}
		if !deliveryBody(c, &b) {
			return
		}
		e := s.Claim(c.Request.Context(), deliveryActor(c), c.Param("deliveryID"), b.RouteID, b.ExpectedRevision)
		deliveryResult(c, gin.H{"claimed": e == nil}, e)
	})
}
