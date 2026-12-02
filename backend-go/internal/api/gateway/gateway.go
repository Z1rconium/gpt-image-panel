package gateway

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"log/slog"
	"net"
	"net/http"
	"net/http/httputil"
	"net/url"
	"strings"
	"time"

	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/api/middleware"
	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/api/routers"
	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/config"
	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/core/observability"
	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/integrations/nodeimage"
	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/integrations/promptoptimizer"
	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/integrations/turnstile"
	accesssvc "github.com/Z1rconium/gpt-image-panel/backend-go/internal/services/access"
	agentsvc "github.com/Z1rconium/gpt-image-panel/backend-go/internal/services/agent"
	assistantsvc "github.com/Z1rconium/gpt-image-panel/backend-go/internal/services/assistant"
	galleryjobs "github.com/Z1rconium/gpt-image-panel/backend-go/internal/services/gallery_jobs"
	gallerymaintenance "github.com/Z1rconium/gpt-image-panel/backend-go/internal/services/gallery_maintenance"
	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/services/imagejobs"
	runtimemetrics "github.com/Z1rconium/gpt-image-panel/backend-go/internal/services/runtime_metrics"
	settingssvc "github.com/Z1rconium/gpt-image-panel/backend-go/internal/services/settings"
	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/services/ssefeed"
	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/services/visionpreviews"
	agentstore "github.com/Z1rconium/gpt-image-panel/backend-go/internal/store/agent"
	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/store/coordination"
	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/store/db"
	gallerystore "github.com/Z1rconium/gpt-image-panel/backend-go/internal/store/gallery"
	ijstore "github.com/Z1rconium/gpt-image-panel/backend-go/internal/store/imagejobs"
	settingsstore "github.com/Z1rconium/gpt-image-panel/backend-go/internal/store/settings"
	snippetsstore "github.com/Z1rconium/gpt-image-panel/backend-go/internal/store/snippets"
	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/store/thumbnails"
)

// Gateway is the P1-P5 Strangler Fig edge server: middlewares, native routes, and reverse proxy.
type Gateway struct {
	cfgStore       *config.Store
	logger         *slog.Logger
	static         *routers.StaticHandler
	upstreamURL    *url.URL
	sharedSecret   string
	proxy          *httputil.ReverseProxy
	handler        http.Handler
	db             *db.DB
	metrics        *observability.MetricsStore
	runtimeMetrics *runtimemetrics.Service
}

// GenerateSharedSecret returns a 32-byte random hex secret for Go->Python trusted header auth.
func GenerateSharedSecret() string {
	var b [32]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "fallback-gateway-secret"
	}
	return hex.EncodeToString(b[:])
}

// GatewayOption configures Gateway construction.
type GatewayOption func(*gatewayOptions)

type gatewayOptions struct {
	sharedSecret    string
	staticOpts      []routers.StaticOption
	mwOpts          []middleware.AccessControlOption
	db              *db.DB
	metrics         *observability.MetricsStore
	runtimeMetrics  *runtimemetrics.Service
	turnstileClient *turnstile.Client
	galleryJobs     *galleryjobs.Service
	galleryMaint    *gallerymaintenance.Service
	settingsStore   *settingsstore.Store
	thumbsStore     *thumbnails.Store
	nodeImageClient *nodeimage.Client
	imageJobs       *imagejobs.Service
	promptOptimizer *promptoptimizer.Client
	visionPreviews  *visionpreviews.Service
	settingsSvc     *settingssvc.Service
	assistantSvc    *assistantsvc.Service
	agentSvc        *agentsvc.Service
	sseLimiter      *ssefeed.Limiter
	topology        *ssefeed.InstanceTopology
}

// WithSharedSecret pins the Go<->Python X-Gateway-Secret header value.
func WithSharedSecret(secret string) GatewayOption {
	return func(o *gatewayOptions) {
		o.sharedSecret = secret
	}
}

// WithStaticOptions forwards options to routers.NewStaticHandler.
func WithStaticOptions(opts ...routers.StaticOption) GatewayOption {
	return func(o *gatewayOptions) {
		o.staticOpts = append(o.staticOpts, opts...)
	}
}

// WithMiddlewareOptions forwards options to middleware constructors.
func WithMiddlewareOptions(opts ...middleware.AccessControlOption) GatewayOption {
	return func(o *gatewayOptions) {
		o.mwOpts = append(o.mwOpts, opts...)
	}
}

// WithDB attaches the SQLite store/db layer enabling P2 native routes.
func WithDB(database *db.DB) GatewayOption {
	return func(o *gatewayOptions) {
		o.db = database
	}
}

// WithMetrics attaches a MetricsStore for HTTP, gallery, and DB metrics.
func WithMetrics(m *observability.MetricsStore) GatewayOption {
	return func(o *gatewayOptions) {
		o.metrics = m
	}
}

// WithRuntimeMetrics attaches the runtime_metrics Service for /api/metrics and config reload hooks.
func WithRuntimeMetrics(rm *runtimemetrics.Service) GatewayOption {
	return func(o *gatewayOptions) {
		o.runtimeMetrics = rm
	}
}

// WithTurnstileClient injects a custom Turnstile client (used in tests).
func WithTurnstileClient(c *turnstile.Client) GatewayOption {
	return func(o *gatewayOptions) {
		o.turnstileClient = c
	}
}

// WithGalleryJobs attaches a shared galleryjobs.Service to Gateway.
func WithGalleryJobs(s *galleryjobs.Service) GatewayOption {
	return func(o *gatewayOptions) { o.galleryJobs = s }
}

// WithGalleryMaintenance attaches a shared gallerymaintenance.Service to Gateway.
func WithGalleryMaintenance(s *gallerymaintenance.Service) GatewayOption {
	return func(o *gatewayOptions) { o.galleryMaint = s }
}

// WithSettingsStore attaches a settings store to Gateway.
func WithSettingsStore(s *settingsstore.Store) GatewayOption {
	return func(o *gatewayOptions) { o.settingsStore = s }
}

// WithThumbnailsStore attaches a thumbnails store to Gateway.
func WithThumbnailsStore(s *thumbnails.Store) GatewayOption {
	return func(o *gatewayOptions) { o.thumbsStore = s }
}

// WithNodeImageClient injects a NodeImage client (used in tests).
func WithNodeImageClient(c *nodeimage.Client) GatewayOption {
	return func(o *gatewayOptions) { o.nodeImageClient = c }
}

// WithImageJobs attaches a shared imagejobs.Service to Gateway.
func WithImageJobs(s *imagejobs.Service) GatewayOption {
	return func(o *gatewayOptions) { o.imageJobs = s }
}

// WithPromptOptimizerClient injects a custom prompt optimizer client (used in tests).
func WithPromptOptimizerClient(c *promptoptimizer.Client) GatewayOption {
	return func(o *gatewayOptions) { o.promptOptimizer = c }
}

// WithVisionPreviews attaches a shared visionpreviews.Service to Gateway.
func WithVisionPreviews(s *visionpreviews.Service) GatewayOption {
	return func(o *gatewayOptions) { o.visionPreviews = s }
}

// WithSettingsService attaches a shared settings Service to Gateway.
func WithSettingsService(s *settingssvc.Service) GatewayOption {
	return func(o *gatewayOptions) { o.settingsSvc = s }
}

// WithAssistantService attaches a shared assistant Service to Gateway.
func WithAssistantService(s *assistantsvc.Service) GatewayOption {
	return func(o *gatewayOptions) { o.assistantSvc = s }
}

// WithAgentService attaches a shared agent Service to Gateway.
func WithAgentService(s *agentsvc.Service) GatewayOption {
	return func(o *gatewayOptions) { o.agentSvc = s }
}

// WithSSELimiter attaches a shared ssefeed.Limiter to Gateway fallback services.
func WithSSELimiter(lim *ssefeed.Limiter) GatewayOption {
	return func(o *gatewayOptions) { o.sseLimiter = lim }
}

// WithTopology attaches a shared ssefeed.InstanceTopology to Gateway fallback services.
func WithTopology(t *ssefeed.InstanceTopology) GatewayOption {
	return func(o *gatewayOptions) { o.topology = t }
}

type statusCaptureWriter struct {
	w          http.ResponseWriter
	statusCode int
}

func (s *statusCaptureWriter) Header() http.Header { return s.w.Header() }
func (s *statusCaptureWriter) WriteHeader(code int) {
	s.statusCode = code
	s.w.WriteHeader(code)
}
func (s *statusCaptureWriter) Write(p []byte) (int, error) {
	if s.statusCode == 0 {
		s.statusCode = http.StatusOK
	}
	return s.w.Write(p)
}
func (s *statusCaptureWriter) Unwrap() http.ResponseWriter { return s.w }

// New builds the Strangler Fig Gateway with the full middleware chain, native routes, and reverse-proxy upstream.
func New(cfgStore *config.Store, upstreamURL *url.URL, logger *slog.Logger, opts ...GatewayOption) *Gateway {
	var goOpts gatewayOptions
	for _, opt := range opts {
		opt(&goOpts)
	}
	if goOpts.sharedSecret == "" {
		goOpts.sharedSecret = GenerateSharedSecret()
	}

	g := &Gateway{
		cfgStore:       cfgStore,
		logger:         logger,
		static:         routers.NewStaticHandler(cfgStore, goOpts.staticOpts...),
		upstreamURL:    upstreamURL,
		sharedSecret:   goOpts.sharedSecret,
		db:             goOpts.db,
		metrics:        goOpts.metrics,
		runtimeMetrics: goOpts.runtimeMetrics,
	}

	if upstreamURL != nil {
		tr := &http.Transport{
			Proxy: nil,
			DialContext: (&net.Dialer{
				Timeout:   5 * time.Second,
				KeepAlive: 30 * time.Second,
			}).DialContext,
			MaxIdleConns:          256,
			MaxIdleConnsPerHost:   256,
			IdleConnTimeout:       90 * time.Second,
			DisableCompression:    true,
			ResponseHeaderTimeout: 0, // Allow long SSE / generation streams.
		}

		rp := &httputil.ReverseProxy{
			FlushInterval: -1, // Immediate flush for SSE streams.
			Transport:     tr,
			Rewrite: func(pr *httputil.ProxyRequest) {
				pr.SetURL(upstreamURL)
				// Preserve original Host for Python's host_validation.
				pr.Out.Host = pr.In.Host
				// Preserve incoming X-Forwarded-* verbatim (never call pr.SetXForwarded).
				for _, hdr := range []string{"X-Forwarded-For", "X-Forwarded-Host", "X-Forwarded-Proto"} {
					if vals := pr.In.Header.Values(hdr); len(vals) > 0 {
						pr.Out.Header[hdr] = append([]string(nil), vals...)
					} else {
						pr.Out.Header.Del(hdr)
					}
				}
				// Strip any client-spoofed gateway headers before setting authoritative ones.
				pr.Out.Header.Del("X-Gateway-Client-IP")
				pr.Out.Header.Del("X-Gateway-Secret")
				pr.Out.Header.Del("X-Gateway-Trusted-Proxy")
				// Request uncompressed upstream bytes so Go TextOnlyGZip compresses once.
				pr.Out.Header.Del("Accept-Encoding")

				if clientIP := middleware.ClientIPFromContext(pr.In.Context()); clientIP != "" {
					pr.Out.Header.Set("X-Gateway-Client-IP", clientIP)
				}
				if middleware.TrustedProxyFromContext(pr.In.Context()) {
					pr.Out.Header.Set("X-Gateway-Trusted-Proxy", "1")
				}
				if g.sharedSecret != "" {
					pr.Out.Header.Set("X-Gateway-Secret", g.sharedSecret)
				}
				if corrID := middleware.CorrelationIDFromContext(pr.In.Context()); corrID != "" {
					pr.Out.Header.Set("X-Correlation-ID", corrID)
				}
			},
			ErrorHandler: func(w http.ResponseWriter, r *http.Request, err error) {
				if errors.Is(err, middleware.ErrBodyTooLarge) {
					middleware.WriteBodyLimitError(w, http.StatusRequestEntityTooLarge, "Request body too large")
					return
				}
				if r.Context().Err() != nil {
					// Client disconnected (e.g. SSE stream closed).
					return
				}
				if g.logger != nil {
					g.logger.Error("Upstream proxy error", "path", r.URL.Path, "error", err.Error())
				}
				middleware.WriteError(
					w,
					middleware.CorrelationIDFromContext(r.Context()),
					http.StatusBadGateway,
					"upstream_error",
					"Upstream backend unavailable",
					nil,
					false,
				)
			},
		}
		g.proxy = rp
	}

	mux := http.NewServeMux()

	serveProxy := func(w http.ResponseWriter, r *http.Request) {
		if g.metrics != nil {
			g.metrics.Increment("gateway.proxied_requests", 1)
		}
		g.proxy.ServeHTTP(w, r)
	}

	proxyOrNotFound := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if g.proxy != nil {
			serveProxy(w, r)
			return
		}
		middleware.WriteError(
			w,
			middleware.CorrelationIDFromContext(r.Context()),
			http.StatusNotFound,
			"not_found",
			"Not found",
			nil,
			false,
		)
	})

	routeActive := func(routeKey string) bool {
		return g.cfgStore.Load().RouteEnabled(routeKey) || g.proxy == nil
	}
	registerRoute := func(routeKey, pattern string, native http.HandlerFunc) {
		mux.HandleFunc(pattern, func(w http.ResponseWriter, r *http.Request) {
			if routeActive(routeKey) {
				native(w, r)
				return
			}
			proxyOrNotFound(w, r)
		})
	}
	methodNotAllowedOrProxy := func(w http.ResponseWriter, r *http.Request, allow string) {
		if g.proxy != nil {
			serveProxy(w, r)
			return
		}
		w.Header().Set("Allow", allow)
		middleware.WriteError(
			w,
			middleware.CorrelationIDFromContext(r.Context()),
			http.StatusMethodNotAllowed,
			"method_not_allowed",
			"Method Not Allowed",
			nil,
			false,
		)
	}
	registerMethodPath := func(routeKey, pathPattern, allowedMethod string, native http.HandlerFunc) {
		mux.HandleFunc(pathPattern, func(w http.ResponseWriter, r *http.Request) {
			if r.Method == allowedMethod {
				if routeActive(routeKey) {
					native(w, r)
					return
				}
				proxyOrNotFound(w, r)
				return
			}
			methodNotAllowedOrProxy(w, r, allowedMethod)
		})
	}
	registerGetHead := func(routeKey, pathPattern string, native http.HandlerFunc) {
		mux.HandleFunc(pathPattern, func(w http.ResponseWriter, r *http.Request) {
			if r.Method == http.MethodGet || r.Method == http.MethodHead {
				if routeActive(routeKey) {
					native(w, r)
					return
				}
				proxyOrNotFound(w, r)
				return
			}
			methodNotAllowedOrProxy(w, r, "GET, HEAD")
		})
	}

	registerRoute("health", "GET /health", g.static.Health)
	registerRoute("version", "GET /api/version", g.static.Version)
	registerRoute("version.latest", "GET /api/version/latest", g.static.LatestVersion)
	registerRoute("static", "GET /{$}", g.static.Index)
	registerRoute("static", "GET /favicon.ico", g.static.Favicon)
	registerGetHead("docs.openapi", "/openapi.json", g.static.OpenAPI)
	registerGetHead("docs.swagger", "/docs", g.static.SwaggerUI)
	registerGetHead("docs.oauth", "/docs/oauth2-redirect", g.static.SwaggerOAuthRedirect)
	registerGetHead("docs.redoc", "/redoc", g.static.ReDoc)

	if g.db != nil {
		coordStore := coordination.NewStore(g.db)
		galStore := gallerystore.NewStore(g.db)
		snipStore := snippetsstore.NewStore(g.db)
		setStore := goOpts.settingsStore
		if setStore == nil {
			setStore = settingsstore.NewStore(g.db, cfgStore)
		}
		thumbStore := goOpts.thumbsStore
		if thumbStore == nil {
			thumbStore = thumbnails.NewStore(g.db, cfgStore)
		}
		if g.metrics == nil {
			g.metrics = observability.NewMetricsStore(2048)
		}
		if g.runtimeMetrics == nil {
			g.runtimeMetrics = runtimemetrics.New(cfgStore, cfgStore.Load(), g.db, coordStore, g.metrics, logger)
		}
		sseLim := goOpts.sseLimiter
		if sseLim == nil {
			sseLim = ssefeed.NewLimiter(cfgStore, coordStore, g.metrics)
		}
		maintSvc := goOpts.galleryMaint
		jobsSvc := goOpts.galleryJobs
		if jobsSvc == nil {
			var jobOpts []galleryjobs.Option
			if goOpts.nodeImageClient != nil {
				jobOpts = append(jobOpts, galleryjobs.WithNodeImageClient(goOpts.nodeImageClient))
			}
			if maintSvc != nil {
				jobOpts = append(jobOpts, galleryjobs.WithKickThumbnail(func() { maintSvc.KickThumbnail() }))
			}
			jobOpts = append(jobOpts, galleryjobs.WithSSELimiter(sseLim))
			if goOpts.topology != nil {
				jobOpts = append(jobOpts, galleryjobs.WithTopology(goOpts.topology))
			}
			jobsSvc = galleryjobs.NewService(cfgStore, coordStore, galStore, setStore, g.metrics, logger, jobOpts...)
		}
		if maintSvc == nil {
			maintSvc = gallerymaintenance.NewService(cfgStore, coordStore, galStore, setStore, thumbStore, jobsSvc, g.metrics, logger)
		}
		ijStore := ijstore.NewStore(g.db, g.metrics)
		imgJobsSvc := goOpts.imageJobs
		if imgJobsSvc == nil {
			imgJobsSvc = imagejobs.NewService(imagejobs.Dependencies{
				CfgStore:      cfgStore,
				DB:            g.db,
				Store:         ijStore,
				Gallery:       galStore,
				Settings:      setStore,
				Coord:         coordStore,
				Metrics:       g.metrics,
				SSELimiter:    sseLim,
				Topology:      goOpts.topology,
				Logger:        logger,
				KickThumbnail: func() { maintSvc.KickThumbnail() },
			})
		}
		promptCli := goOpts.promptOptimizer
		if promptCli == nil {
			promptCli = promptoptimizer.NewClient(cfgStore, nil)
		}
		vpSvc := goOpts.visionPreviews
		if vpSvc == nil {
			vpSvc = visionpreviews.NewService(cfgStore, g.metrics)
			g.runtimeMetrics.SetVisionPreviewGauges(vpSvc.Gauges)
		}
		setSvc := goOpts.settingsSvc
		if setSvc == nil {
			setSvc = settingssvc.NewService(
				cfgStore,
				g.db,
				setStore,
				settingssvc.WithReloadOverallConfig(func(ctx context.Context, includeRestartRequired bool) error {
					if err := g.runtimeMetrics.ReloadOverallConfig(ctx, includeRestartRequired); err != nil {
						return err
					}
					vpSvc.ClearCache()
					return nil
				}),
			)
		}
		assistSvc := goOpts.assistantSvc
		if assistSvc == nil {
			assistSvc = assistantsvc.NewService(cfgStore, coordStore, setStore, galStore, ijStore, jobsSvc, vpSvc, g.metrics, assistantsvc.WithLogger(logger))
			jobsSvc.SetAIAnalyzeRunner(assistSvc.RunAIAnalyzeJob)
		}
		agSvc := goOpts.agentSvc
		if agSvc == nil {
			agStore := agentstore.NewStore(g.db, cfgStore)
			agOpts := []agentsvc.Option{
				agentsvc.WithLogger(logger),
				agentsvc.WithSSELimiter(sseLim),
			}
			if goOpts.topology != nil {
				agOpts = append(agOpts, agentsvc.WithTopology(goOpts.topology))
			}
			agSvc = agentsvc.NewService(cfgStore, coordStore, agStore, galStore, imgJobsSvc, assistSvc, vpSvc, g.metrics, agOpts...)
		}

		accessHandler := routers.NewAccessHandler(cfgStore, accesssvc.NewService(cfgStore, coordStore, goOpts.turnstileClient))
		filesHandler := routers.NewFilesHandler(cfgStore, galStore, routers.WithOnMissingThumbnail(func(string) {
			maintSvc.KickThumbnail()
		}))
		var galOpts []routers.GalleryOption
		galOpts = append(galOpts, routers.WithGallerySettings(setStore))
		if goOpts.nodeImageClient != nil {
			galOpts = append(galOpts, routers.WithGalleryNodeImageClient(goOpts.nodeImageClient))
		}
		galleryHandler := routers.NewGalleryHandler(cfgStore, galStore, g.metrics, logger, galOpts...)
		collectionsHandler := routers.NewCollectionsHandler(cfgStore, galStore, jobsSvc)
		batchHandler := routers.NewGalleryBatchHandler(cfgStore, galStore, setStore, jobsSvc, func() { maintSvc.KickFileGC() })
		tasksHandler := routers.NewGalleryTasksHandler(cfgStore, coordStore, galStore, setStore, jobsSvc)
		snippetsHandler := routers.NewSnippetsHandler(cfgStore, snipStore)
		metricsHandler := routers.NewMetricsHandler(cfgStore, g.runtimeMetrics)
		generateHandler := routers.NewGenerateHandler(cfgStore, imgJobsSvc)
		editsHandler := routers.NewEditsHandler(cfgStore, imgJobsSvc)
		promptHandler := routers.NewPromptHandler(cfgStore, setStore, promptCli)
		settingsHandler := routers.NewSettingsHandler(cfgStore, setSvc)
		assistantHandler := routers.NewAssistantHandler(cfgStore, assistSvc)
		agentHandler := routers.NewAgentHandler(cfgStore, agSvc)

		// Access
		registerRoute("access.status", "GET /api/access/status", accessHandler.Status)
		registerRoute("access.unlock", "POST /api/access", accessHandler.Unlock)

		// File serving
		registerRoute("files.image", "GET /api/image/{filename}", filesHandler.ServeImage)
		registerRoute("files.thumb", "GET /api/thumb/{filename}", filesHandler.ServeThumbnail)
		registerRoute("files.download", "GET /api/download/{filename}", filesHandler.DownloadImage)

		// Shared paths registered method-less so Go 1.22 ServeMux proxies disabled/unknown methods without 405 collisions.
		mux.HandleFunc("/api/gallery", func(w http.ResponseWriter, r *http.Request) {
			switch r.Method {
			case http.MethodGet, http.MethodHead:
				if routeActive("gallery.list") {
					galleryHandler.List(w, r)
					return
				}
			case http.MethodDelete:
				if routeActive("gallery.delete_all") {
					batchHandler.DeleteAll(w, r)
					return
				}
			}
			if r.Method != http.MethodGet && r.Method != http.MethodHead && r.Method != http.MethodDelete {
				methodNotAllowedOrProxy(w, r, "DELETE")
				return
			}
			proxyOrNotFound(w, r)
		})
		registerMethodPath("gallery.search", "/api/gallery/search", http.MethodPost, galleryHandler.Search)
		registerMethodPath("gallery.thumbnails_status", "/api/gallery/thumbnails/status", http.MethodPost, galleryHandler.ThumbnailStatuses)

		mux.HandleFunc("/api/gallery/collections", func(w http.ResponseWriter, r *http.Request) {
			switch r.Method {
			case http.MethodGet, http.MethodHead:
				if routeActive("gallery.collections.list") {
					galleryHandler.ListCollections(w, r)
					return
				}
			case http.MethodPost:
				if routeActive("gallery.collections.create") {
					collectionsHandler.CreateCollection(w, r)
					return
				}
			}
			proxyOrNotFound(w, r)
		})
		registerRoute("gallery.collections.reorder", "PUT /api/gallery/collections/order", collectionsHandler.ReorderCollections)
		// 4-segment /api/gallery/{seg1}/{seg2} routes where /collections/{collection_id} and /{image_id}/(collections|favorite|nodeimage-upload)
		// would otherwise collide in Go 1.22 ServeMux specificity rules.
		mux.HandleFunc("/api/gallery/{seg1}/{seg2}", func(w http.ResponseWriter, r *http.Request) {
			seg1 := r.PathValue("seg1")
			seg2 := r.PathValue("seg2")
			if seg1 == "collections" {
				r.SetPathValue("collection_id", seg2)
				switch r.Method {
				case http.MethodPatch:
					if routeActive("gallery.collections.update") {
						collectionsHandler.UpdateCollection(w, r)
						return
					}
				case http.MethodDelete:
					if routeActive("gallery.collections.delete") {
						collectionsHandler.DeleteCollection(w, r)
						return
					}
				}
				proxyOrNotFound(w, r)
				return
			}
			r.SetPathValue("image_id", seg1)
			switch seg2 {
			case "collections":
				if (r.Method == http.MethodGet || r.Method == http.MethodHead) && routeActive("gallery.image_collections") {
					galleryHandler.ImageCollections(w, r)
					return
				}
			case "favorite":
				if r.Method == http.MethodPatch && routeActive("gallery.favorite") {
					galleryHandler.UpdateFavorite(w, r)
					return
				}
			case "nodeimage-upload":
				if r.Method == http.MethodPost && routeActive("gallery.nodeimage_upload") {
					galleryHandler.UploadNodeImage(w, r)
					return
				}
			}
			proxyOrNotFound(w, r)
		})
		registerRoute("gallery.collections.references", "GET /api/gallery/collections/{collection_id}/references", galleryHandler.CollectionReferences)
		registerRoute("gallery.collections.items.reorder", "PUT /api/gallery/collections/{collection_id}/items/order", collectionsHandler.ReorderCollectionItems)
		registerRoute("gallery.collections.items.add", "POST /api/gallery/collections/{collection_id}/items", collectionsHandler.AddCollectionItems)
		registerRoute("gallery.collections.items.remove", "POST /api/gallery/collections/{collection_id}/items/remove", collectionsHandler.RemoveCollectionItems)

		// Gallery batch routes
		registerRoute("gallery.batch.selection_tokens", "POST /api/gallery/batch/selection-tokens", batchHandler.CreateSelectionToken)
		registerRoute("gallery.batch.delete", "POST /api/gallery/batch/delete", batchHandler.DeleteBatch)
		registerRoute("gallery.batch.favorite", "PATCH /api/gallery/batch/favorite", batchHandler.UpdateBatchFavorite)
		registerRoute("gallery.batch.download", "POST /api/gallery/batch/download", batchHandler.DownloadBatch)
		registerRoute("gallery.batch.nodeimage_upload", "POST /api/gallery/batch/nodeimage-upload", batchHandler.UploadBatchNodeImage)

		// Gallery tasks, downloads, imports & SSE
		registerMethodPath("gallery.direct_export.create", "/api/gallery/direct-export-jobs", http.MethodPost, tasksHandler.CreateDirectExportJob)
		registerRoute("gallery.direct_export.get", "GET /api/gallery/direct-export-jobs/{job_id}", tasksHandler.GetDirectExportJob)
		registerRoute("gallery.direct_export.events", "GET /api/gallery/direct-export-jobs/{job_id}/events", tasksHandler.StreamDirectExportJobEvents)
		registerMethodPath("gallery.export.create", "/api/gallery/export-jobs", http.MethodPost, tasksHandler.CreateExportJob)
		registerRoute("gallery.export.get", "GET /api/gallery/export-jobs/{job_id}", tasksHandler.GetExportJob)
		registerRoute("gallery.export.events", "GET /api/gallery/export-jobs/{job_id}/events", tasksHandler.StreamExportJobEvents)
		registerRoute("gallery.export.download", "GET /api/gallery/export-jobs/{job_id}/download", tasksHandler.DownloadExportJob)
		registerMethodPath("gallery.sync.create", "/api/gallery/sync-jobs", http.MethodPost, tasksHandler.CreateSyncJob)
		registerRoute("gallery.sync.get", "GET /api/gallery/sync-jobs/{job_id}", tasksHandler.GetSyncJob)
		registerRoute("gallery.sync.events", "GET /api/gallery/sync-jobs/{job_id}/events", tasksHandler.StreamSyncJobEvents)
		registerRoute("gallery.import.get", "GET /api/gallery/import-jobs/{job_id}", tasksHandler.GetImportJob)
		registerRoute("gallery.import.events", "GET /api/gallery/import-jobs/{job_id}/events", tasksHandler.StreamImportJobEvents)
		mux.HandleFunc("/api/gallery/nodeimage-upload-jobs/{job_id}", func(w http.ResponseWriter, r *http.Request) {
			switch r.Method {
			case http.MethodGet, http.MethodHead:
				if routeActive("gallery.nodeimage.get") {
					tasksHandler.GetNodeImageUploadJob(w, r)
					return
				}
			case http.MethodDelete:
				if routeActive("gallery.nodeimage.cancel_delete") {
					tasksHandler.CancelNodeImageUploadJob(w, r)
					return
				}
			}
			proxyOrNotFound(w, r)
		})
		registerRoute("gallery.nodeimage.events", "GET /api/gallery/nodeimage-upload-jobs/{job_id}/events", tasksHandler.StreamNodeImageUploadJobEvents)
		registerRoute("gallery.nodeimage.cancel", "POST /api/gallery/nodeimage-upload-jobs/{job_id}/cancel", tasksHandler.CancelNodeImageUploadJob)
		registerRoute("gallery.download_all", "GET /api/download-all", tasksHandler.DownloadAll)
		registerRoute("gallery.import", "POST /api/import", tasksHandler.ImportArchive)

		// Per-image 3-segment route registered method-less to pair GET/HEAD detail with DELETE item
		mux.HandleFunc("/api/gallery/{image_id}", func(w http.ResponseWriter, r *http.Request) {
			switch r.Method {
			case http.MethodGet, http.MethodHead:
				if routeActive("gallery.detail") {
					galleryHandler.Detail(w, r)
					return
				}
			case http.MethodDelete:
				if routeActive("gallery.delete_item") {
					batchHandler.DeleteItem(w, r)
					return
				}
			}
			proxyOrNotFound(w, r)
		})

		// Prompt snippets CRUD
		registerRoute("snippets.list", "GET /api/prompt-snippets", snippetsHandler.List)
		registerRoute("snippets.create", "POST /api/prompt-snippets", snippetsHandler.Create)
		registerRoute("snippets.search", "POST /api/prompt-snippets/search", snippetsHandler.Search)
		registerRoute("snippets.update", "PATCH /api/prompt-snippets/{snippet_id}", snippetsHandler.Update)
		registerRoute("snippets.delete", "DELETE /api/prompt-snippets/{snippet_id}", snippetsHandler.Delete)

		// Image generation, jobs, masks, markups, edits, SSE (P4)
		registerMethodPath("generate.create", "/api/generate", http.MethodPost, generateHandler.Generate)
		mux.HandleFunc("/api/generate/jobs", func(w http.ResponseWriter, r *http.Request) {
			if r.Method == http.MethodGet || r.Method == http.MethodHead {
				if routeActive("generate.jobs.list") {
					generateHandler.ListJobs(w, r)
					return
				}
				proxyOrNotFound(w, r)
				return
			}
			methodNotAllowedOrProxy(w, r, "GET, HEAD")
		})
		registerRoute("generate.jobs.events", "GET /api/generate/jobs/events", generateHandler.StreamJobs)
		registerMethodPath("generate.jobs.clear_history", "/api/generate/jobs/history", http.MethodDelete, generateHandler.ClearHistory)
		mux.HandleFunc("/api/generate/{job_id}", func(w http.ResponseWriter, r *http.Request) {
			switch r.Method {
			case http.MethodGet, http.MethodHead:
				if routeActive("generate.get") {
					generateHandler.GetJob(w, r)
					return
				}
				proxyOrNotFound(w, r)
				return
			case http.MethodDelete:
				if routeActive("generate.cancel") {
					generateHandler.CancelJob(w, r)
					return
				}
				proxyOrNotFound(w, r)
				return
			}
			methodNotAllowedOrProxy(w, r, "GET, HEAD, DELETE")
		})
		registerRoute("generate.diagnostics", "GET /api/generate/{job_id}/diagnostics", generateHandler.GetDiagnostics)
		registerMethodPath("generate.mask.restore", "/api/generate/{job_id}/mask/restore", http.MethodPost, generateHandler.RestoreMask)
		registerRoute("generate.mask.get", "GET /api/generate/{job_id}/mask", generateHandler.GetMask)
		registerMethodPath("generate.markup.restore", "/api/generate/{job_id}/markup/restore", http.MethodPost, generateHandler.RestoreMarkup)
		registerRoute("generate.markup.get", "GET /api/generate/{job_id}/markup", generateHandler.GetMarkup)
		registerRoute("generate.events", "GET /api/generate/{job_id}/events", generateHandler.StreamJob)

		registerMethodPath("edits.create", "/api/edits", http.MethodPost, editsHandler.EditImage)
		registerMethodPath("edits.from_gallery", "/api/edits/from-gallery/{image_id}", http.MethodPost, editsHandler.EditFromGallery)

		// Prompt optimizer (P4)
		mux.HandleFunc("/api/prompt/optimizer-system-prompt", func(w http.ResponseWriter, r *http.Request) {
			switch r.Method {
			case http.MethodGet, http.MethodHead:
				if routeActive("prompt.system_prompt.get") {
					promptHandler.GetSystemPrompt(w, r)
					return
				}
				proxyOrNotFound(w, r)
				return
			case http.MethodPost:
				if routeActive("prompt.system_prompt.update") {
					promptHandler.UpdateSystemPrompt(w, r)
					return
				}
				proxyOrNotFound(w, r)
				return
			}
			methodNotAllowedOrProxy(w, r, "GET, HEAD, POST")
		})
		registerMethodPath("prompt.optimize", "/api/prompt/optimize", http.MethodPost, promptHandler.Optimize)
		registerMethodPath("prompt.health", "/api/prompt/optimizer-health", http.MethodPost, promptHandler.Health)

		// Settings, Presets, Provider Mapping, R2 Health, Overall Config (P5)
		mux.HandleFunc("/api/settings", func(w http.ResponseWriter, r *http.Request) {
			switch r.Method {
			case http.MethodGet, http.MethodHead:
				if routeActive("settings.get") {
					settingsHandler.GetSettings(w, r)
					return
				}
				proxyOrNotFound(w, r)
				return
			case http.MethodPost:
				if routeActive("settings.update") {
					settingsHandler.UpdateSettings(w, r)
					return
				}
				proxyOrNotFound(w, r)
				return
			}
			methodNotAllowedOrProxy(w, r, "GET, HEAD, POST")
		})
		mux.HandleFunc("/api/settings/overall-config", func(w http.ResponseWriter, r *http.Request) {
			switch r.Method {
			case http.MethodGet, http.MethodHead:
				if routeActive("settings.overall_config.get") {
					settingsHandler.GetOverallConfig(w, r)
					return
				}
				proxyOrNotFound(w, r)
				return
			case http.MethodPut:
				if routeActive("settings.overall_config.update") {
					settingsHandler.UpdateOverallConfig(w, r)
					return
				}
				if g.proxy != nil {
					cw := &statusCaptureWriter{w: w}
					serveProxy(cw, r)
					if cw.statusCode >= 200 && cw.statusCode < 300 && g.runtimeMetrics != nil {
						if err := g.runtimeMetrics.ReloadOverallConfig(r.Context(), false); err != nil && g.logger != nil {
							g.logger.Warn("Failed to reload overall config after PUT", slog.String("error", err.Error()))
						}
					}
					return
				}
				proxyOrNotFound(w, r)
				return
			}
			methodNotAllowedOrProxy(w, r, "GET, HEAD, PUT")
		})
		registerMethodPath("settings.presets.create", "/api/settings/presets", http.MethodPost, settingsHandler.CreatePreset)
		registerMethodPath("settings.presets.export", "/api/settings/presets/export", http.MethodPost, settingsHandler.ExportPreset)
		registerMethodPath("settings.presets.import_preview", "/api/settings/presets/import/preview", http.MethodPost, settingsHandler.PreviewImportPresets)
		registerMethodPath("settings.presets.import", "/api/settings/presets/import", http.MethodPost, settingsHandler.ImportPresets)
		registerMethodPath("settings.presets.order", "/api/settings/presets/order", http.MethodPut, settingsHandler.ReorderPresets)
		registerMethodPath("settings.presets.delete", "/api/settings/presets/{preset_id}", http.MethodDelete, settingsHandler.DeletePreset)
		registerMethodPath("settings.presets.activate", "/api/settings/presets/{preset_id}/activate", http.MethodPost, settingsHandler.ActivatePreset)
		registerMethodPath("settings.presets.health", "/api/settings/presets/{preset_id}/health", http.MethodPost, settingsHandler.CheckPresetHealth)
		registerGetHead("settings.provider_mapping.prompt", "/api/settings/provider-mapping/prompt", settingsHandler.GetProviderMappingPrompt)
		registerMethodPath("settings.provider_mapping.validate", "/api/settings/provider-mapping/validate", http.MethodPost, settingsHandler.ValidateProviderMapping)
		registerMethodPath("settings.r2.health", "/api/settings/r2/health", http.MethodPost, settingsHandler.CheckR2Health)

		// AI Assistant (P5)
		registerMethodPath("assistant.health", "/api/assistant/health", http.MethodPost, assistantHandler.Health)
		registerMethodPath("assistant.prompt.rewrite", "/api/assistant/prompt/rewrite", http.MethodPost, assistantHandler.RewritePrompt)
		registerMethodPath("assistant.prompt.check", "/api/assistant/prompt/check", http.MethodPost, assistantHandler.CheckPrompt)
		registerMethodPath("assistant.prompt.variants", "/api/assistant/prompt/variants", http.MethodPost, assistantHandler.PromptVariants)
		registerMethodPath("assistant.generate.recommend_params", "/api/assistant/generate/recommend-params", http.MethodPost, assistantHandler.RecommendParams)
		registerMethodPath("assistant.jobs.diagnose", "/api/assistant/jobs/{job_id}/diagnose", http.MethodPost, assistantHandler.DiagnoseJob)
		registerMethodPath("assistant.edit.plan", "/api/assistant/edit/plan", http.MethodPost, assistantHandler.PlanEdit)
		registerMethodPath("assistant.image.prompt", "/api/assistant/image/prompt", http.MethodPost, assistantHandler.UploadedImagePrompt)
		registerMethodPath("assistant.image.prompt.optimize", "/api/assistant/image/prompt/optimize", http.MethodPost, assistantHandler.OptimizeUploadedImagePrompt)
		registerMethodPath("assistant.gallery.batch_analyze", "/api/assistant/gallery/batch/analyze", http.MethodPost, assistantHandler.BatchAnalyzeGallery)
		registerGetHead("assistant.gallery.batch_analyze.get", "/api/assistant/gallery/batch/analyze/{job_id}", assistantHandler.GetBatchAnalyzeJob)
		registerGetHead("assistant.gallery.batch_analyze.events", "/api/assistant/gallery/batch/analyze/{job_id}/events", assistantHandler.StreamBatchAnalyzeJob)
		registerGetHead("assistant.gallery.metadata", "/api/assistant/gallery/{image_id}/metadata", assistantHandler.GetGalleryMetadata)
		registerMethodPath("assistant.gallery.describe", "/api/assistant/gallery/{image_id}/describe", http.MethodPost, assistantHandler.DescribeGalleryImage)
		registerMethodPath("assistant.gallery.prompt", "/api/assistant/gallery/{image_id}/prompt", http.MethodPost, assistantHandler.PromptGalleryImage)
		registerMethodPath("assistant.gallery.analyze", "/api/assistant/gallery/{image_id}/analyze", http.MethodPost, assistantHandler.AnalyzeGalleryImage)

		// Agent (P5)
		mux.HandleFunc("/api/agent/conversations", func(w http.ResponseWriter, r *http.Request) {
			switch r.Method {
			case http.MethodGet, http.MethodHead:
				if routeActive("agent.conversations.list") {
					agentHandler.ListConversations(w, r)
					return
				}
				proxyOrNotFound(w, r)
				return
			case http.MethodPost:
				if routeActive("agent.conversations.create") {
					agentHandler.CreateConversation(w, r)
					return
				}
				proxyOrNotFound(w, r)
				return
			}
			methodNotAllowedOrProxy(w, r, "GET, HEAD, POST")
		})
		mux.HandleFunc("/api/agent/conversations/{conversation_id}", func(w http.ResponseWriter, r *http.Request) {
			switch r.Method {
			case http.MethodGet, http.MethodHead:
				if routeActive("agent.conversations.get") {
					agentHandler.GetConversation(w, r)
					return
				}
				proxyOrNotFound(w, r)
				return
			case http.MethodPatch:
				if routeActive("agent.conversations.rename") {
					agentHandler.RenameConversation(w, r)
					return
				}
				proxyOrNotFound(w, r)
				return
			case http.MethodDelete:
				if routeActive("agent.conversations.delete") {
					agentHandler.DeleteConversation(w, r)
					return
				}
				proxyOrNotFound(w, r)
				return
			}
			methodNotAllowedOrProxy(w, r, "GET, HEAD, PATCH, DELETE")
		})
		registerMethodPath("agent.conversations.branch", "/api/agent/conversations/{conversation_id}/branch", http.MethodPatch, agentHandler.SelectBranch)
		registerMethodPath("agent.turns.start", "/api/agent/conversations/{conversation_id}/turns", http.MethodPost, agentHandler.StartTurn)
		registerGetHead("agent.turns.get", "/api/agent/turns/{turn_id}", agentHandler.GetTurnStatus)
		registerMethodPath("agent.turns.cancel", "/api/agent/turns/{turn_id}/cancel", http.MethodPost, agentHandler.CancelTurn)
		registerGetHead("agent.turns.events", "/api/agent/turns/{turn_id}/events", agentHandler.StreamTurnEvents)

		// Metrics
		registerRoute("metrics.json", "GET /api/metrics", metricsHandler.GetMetrics)
		registerRoute("metrics.prometheus", "GET /api/metrics/prometheus", metricsHandler.GetPrometheus)
	}

	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		if routeActive("static") && (r.Method == http.MethodGet || r.Method == http.MethodHead) {
			p := r.URL.Path
			if p != "/health" && p != "/api" && !strings.HasPrefix(p, "/api/") {
				g.static.ServePath(w, r, p)
				return
			}
		}
		if g.proxy == nil && r.Method != http.MethodGet && r.Method != http.MethodHead {
			// The methodless SPA fallback would otherwise turn known API paths into 404s.
			probe := *r
			for _, method := range []string{http.MethodGet, http.MethodPost, http.MethodPut, http.MethodPatch, http.MethodDelete} {
				probe.Method = method
				_, pattern := mux.Handler(&probe)
				if strings.HasPrefix(pattern, method+" ") {
					methodNotAllowedOrProxy(w, r, method)
					return
				}
			}
		}
		proxyOrNotFound(w, r)
	})

	mwOpts := append([]middleware.AccessControlOption(nil), goOpts.mwOpts...)
	if g.metrics != nil {
		m := g.metrics
		mwOpts = append(mwOpts, middleware.WithRequestMetricHook(func(durationMs float64) {
			m.ObserveMs("http.request", durationMs)
		}))
	}

	// Middleware execution order (outer -> inner): BodyLimit -> TextOnlyGZip -> AccessControl -> Mux.
	chain := middleware.BodyLimit(cfgStore, mwOpts...)(
		middleware.TextOnlyGZip(middleware.DefaultGZipMinimumSize)(
			middleware.AccessControl(cfgStore, logger, mwOpts...)(mux),
		),
	)
	g.handler = chain
	return g
}

// Handler returns the root HTTP handler wrapped in the complete middleware stack.
func (g *Gateway) Handler() http.Handler {
	return g.handler
}

// SharedSecret returns the per-process secret sent to Python via X-Gateway-Secret.
func (g *Gateway) SharedSecret() string {
	return g.sharedSecret
}
