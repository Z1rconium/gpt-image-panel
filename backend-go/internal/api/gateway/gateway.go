package gateway

import (
	"log/slog"
	"net/http"
	"strings"

	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/api/middleware"
	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/api/routers"
	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/app"
)

// Gateway is the HTTP edge server wiring middleware, native Go routers, and SPA static assets.
type Gateway struct {
	static  *routers.StaticHandler
	handler http.Handler
}

// GatewayOption configures Gateway construction.
type GatewayOption func(*gatewayOptions)

type gatewayOptions struct {
	staticOpts []routers.StaticOption
}

// WithStaticOptions forwards options to routers.NewStaticHandler.
func WithStaticOptions(opts ...routers.StaticOption) GatewayOption {
	return func(o *gatewayOptions) {
		o.staticOpts = append(o.staticOpts, opts...)
	}
}

// New builds the HTTP Gateway backed by app.Container with the full middleware stack and declarative routes.
func New(container *app.Container, opts ...GatewayOption) *Gateway {
	var goOpts gatewayOptions
	for _, opt := range opts {
		if opt != nil {
			opt(&goOpts)
		}
	}

	cfgStore := container.CfgStore
	logger := container.Logger
	if logger == nil {
		logger = slog.Default()
	}

	g := &Gateway{
		static: routers.NewStaticHandler(cfgStore, goOpts.staticOpts...),
	}

	mux := http.NewServeMux()

	notFound := func(w http.ResponseWriter, r *http.Request) {
		middleware.WriteError(
			w,
			middleware.CorrelationIDFromContext(r.Context()),
			http.StatusNotFound,
			"not_found",
			"Not found",
			nil,
			false,
		)
	}
	methodNotAllowed := func(w http.ResponseWriter, r *http.Request, allow string) {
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
	registerMethodPath := func(pathPattern, allowedMethod string, native http.HandlerFunc) {
		mux.HandleFunc(pathPattern, func(w http.ResponseWriter, r *http.Request) {
			if r.Method == allowedMethod {
				native(w, r)
				return
			}
			methodNotAllowed(w, r, allowedMethod)
		})
	}
	registerGetHead := func(pathPattern string, native http.HandlerFunc) {
		mux.HandleFunc(pathPattern, func(w http.ResponseWriter, r *http.Request) {
			if r.Method == http.MethodGet || r.Method == http.MethodHead {
				native(w, r)
				return
			}
			methodNotAllowed(w, r, "GET, HEAD")
		})
	}

	mux.HandleFunc("GET /health", g.static.Health)
	mux.HandleFunc("GET /api/version", g.static.Version)
	mux.HandleFunc("GET /api/version/latest", g.static.LatestVersion)
	mux.HandleFunc("GET /{$}", g.static.Index)
	mux.HandleFunc("GET /favicon.ico", g.static.Favicon)
	registerGetHead("/openapi.json", g.static.OpenAPI)
	registerGetHead("/docs", g.static.SwaggerUI)
	registerGetHead("/docs/oauth2-redirect", g.static.SwaggerOAuthRedirect)
	registerGetHead("/redoc", g.static.ReDoc)

	if container.DB != nil {
		accessHandler := routers.NewAccessHandler(cfgStore, container.AccessSvc)
		filesHandler := routers.NewFilesHandler(cfgStore, container.Gallery, routers.WithOnMissingThumbnail(func(string) {
			container.GalleryMaint.KickThumbnail()
		}))
		var galOpts []routers.GalleryOption
		if container.Settings != nil {
			galOpts = append(galOpts, routers.WithGallerySettings(container.Settings))
		}
		galleryHandler := routers.NewGalleryHandler(cfgStore, container.Gallery, container.Metrics, logger, galOpts...)
		collectionsHandler := routers.NewCollectionsHandler(cfgStore, container.Gallery, container.GalleryJobs)
		batchHandler := routers.NewGalleryBatchHandler(cfgStore, container.GalleryJobs, func() {
			container.GalleryMaint.KickFileGC()
		})
		tasksHandler := routers.NewGalleryTasksHandler(cfgStore, container.GalleryJobs)
		snippetsHandler := routers.NewSnippetsHandler(cfgStore, container.Snippets)
		metricsHandler := routers.NewMetricsHandler(cfgStore, container.RuntimeMetrics)
		generateHandler := routers.NewGenerateHandler(cfgStore, container.ImageJobs)
		editsHandler := routers.NewEditsHandler(cfgStore, container.ImageJobs)
		promptHandler := routers.NewPromptHandler(cfgStore, container.AssistantSvc)
		settingsHandler := routers.NewSettingsHandler(cfgStore, container.SettingsSvc)
		assistantHandler := routers.NewAssistantHandler(cfgStore, container.AssistantSvc)
		agentHandler := routers.NewAgentHandler(cfgStore, container.AgentSvc)

		// Access
		mux.HandleFunc("GET /api/access/status", accessHandler.Status)
		mux.HandleFunc("POST /api/access", accessHandler.Unlock)

		// File serving
		mux.HandleFunc("GET /api/image/{filename}", filesHandler.ServeImage)
		mux.HandleFunc("GET /api/thumb/{filename}", filesHandler.ServeThumbnail)
		mux.HandleFunc("GET /api/download/{filename}", filesHandler.DownloadImage)

		// Gallery & collections
		mux.HandleFunc("/api/gallery", func(w http.ResponseWriter, r *http.Request) {
			switch r.Method {
			case http.MethodGet, http.MethodHead:
				galleryHandler.List(w, r)
			case http.MethodDelete:
				batchHandler.DeleteAll(w, r)
			default:
				// Match v2.0.1 Starlette Allow header on /api/gallery (test_migration_replay.py).
				methodNotAllowed(w, r, "DELETE")
			}
		})
		registerMethodPath("/api/gallery/search", http.MethodPost, galleryHandler.Search)
		registerMethodPath("/api/gallery/thumbnails/status", http.MethodPost, galleryHandler.ThumbnailStatuses)

		mux.HandleFunc("/api/gallery/collections", func(w http.ResponseWriter, r *http.Request) {
			switch r.Method {
			case http.MethodGet, http.MethodHead:
				galleryHandler.ListCollections(w, r)
			case http.MethodPost:
				collectionsHandler.CreateCollection(w, r)
			default:
				methodNotAllowed(w, r, "GET, HEAD, POST")
			}
		})
		mux.HandleFunc("PUT /api/gallery/collections/order", collectionsHandler.ReorderCollections)
		// 4-segment /api/gallery/{seg1}/{seg2} routes avoid Go 1.22 ServeMux specificity collisions
		// between /collections/{collection_id} and /{image_id}/(collections|favorite|nodeimage-upload).
		// The method dispatch is table-driven so every segment pair's allowed
		// methods (and its Allow header) stay visible in one place.
		type segMethodHandler struct {
			method  string
			handler http.HandlerFunc
		}
		type segRoute struct {
			seg2     string
			allow    string
			handlers []segMethodHandler
		}
		galleryImageSegRoutes := []segRoute{
			{seg2: "collections", allow: "GET, HEAD", handlers: []segMethodHandler{
				{http.MethodGet, galleryHandler.ImageCollections},
				{http.MethodHead, galleryHandler.ImageCollections},
			}},
			{seg2: "favorite", allow: http.MethodPatch, handlers: []segMethodHandler{
				{http.MethodPatch, galleryHandler.UpdateFavorite},
			}},
			{seg2: "nodeimage-upload", allow: http.MethodPost, handlers: []segMethodHandler{
				{http.MethodPost, galleryHandler.UploadNodeImage},
			}},
		}
		mux.HandleFunc("/api/gallery/{seg1}/{seg2}", func(w http.ResponseWriter, r *http.Request) {
			seg1 := r.PathValue("seg1")
			seg2 := r.PathValue("seg2")
			if seg1 == "collections" {
				r.SetPathValue("collection_id", seg2)
				switch r.Method {
				case http.MethodPatch:
					collectionsHandler.UpdateCollection(w, r)
				case http.MethodDelete:
					collectionsHandler.DeleteCollection(w, r)
				default:
					methodNotAllowed(w, r, "PATCH, DELETE")
				}
				return
			}
			r.SetPathValue("image_id", seg1)
			for _, route := range galleryImageSegRoutes {
				if route.seg2 != seg2 {
					continue
				}
				for _, mh := range route.handlers {
					if r.Method == mh.method {
						mh.handler(w, r)
						return
					}
				}
				methodNotAllowed(w, r, route.allow)
				return
			}
			notFound(w, r)
		})
		mux.HandleFunc("GET /api/gallery/collections/{collection_id}/references", galleryHandler.CollectionReferences)
		mux.HandleFunc("PUT /api/gallery/collections/{collection_id}/items/order", collectionsHandler.ReorderCollectionItems)
		mux.HandleFunc("POST /api/gallery/collections/{collection_id}/items", collectionsHandler.AddCollectionItems)
		mux.HandleFunc("POST /api/gallery/collections/{collection_id}/items/remove", collectionsHandler.RemoveCollectionItems)

		// Gallery batch routes
		mux.HandleFunc("POST /api/gallery/batch/selection-tokens", batchHandler.CreateSelectionToken)
		mux.HandleFunc("POST /api/gallery/batch/delete", batchHandler.DeleteBatch)
		mux.HandleFunc("PATCH /api/gallery/batch/favorite", batchHandler.UpdateBatchFavorite)
		mux.HandleFunc("POST /api/gallery/batch/download", batchHandler.DownloadBatch)
		mux.HandleFunc("POST /api/gallery/batch/nodeimage-upload", batchHandler.UploadBatchNodeImage)

		// Gallery tasks, downloads, imports & SSE
		registerMethodPath("/api/gallery/direct-export-jobs", http.MethodPost, tasksHandler.CreateDirectExportJob)
		mux.HandleFunc("GET /api/gallery/direct-export-jobs/{job_id}", tasksHandler.GetDirectExportJob)
		mux.HandleFunc("GET /api/gallery/direct-export-jobs/{job_id}/events", tasksHandler.StreamDirectExportJobEvents)
		registerMethodPath("/api/gallery/export-jobs", http.MethodPost, tasksHandler.CreateExportJob)
		mux.HandleFunc("GET /api/gallery/export-jobs/{job_id}", tasksHandler.GetExportJob)
		mux.HandleFunc("GET /api/gallery/export-jobs/{job_id}/events", tasksHandler.StreamExportJobEvents)
		mux.HandleFunc("GET /api/gallery/export-jobs/{job_id}/download", tasksHandler.DownloadExportJob)
		registerMethodPath("/api/gallery/sync-jobs", http.MethodPost, tasksHandler.CreateSyncJob)
		mux.HandleFunc("GET /api/gallery/sync-jobs/{job_id}", tasksHandler.GetSyncJob)
		mux.HandleFunc("GET /api/gallery/sync-jobs/{job_id}/events", tasksHandler.StreamSyncJobEvents)
		mux.HandleFunc("GET /api/gallery/import-jobs/{job_id}", tasksHandler.GetImportJob)
		mux.HandleFunc("GET /api/gallery/import-jobs/{job_id}/events", tasksHandler.StreamImportJobEvents)
		mux.HandleFunc("/api/gallery/nodeimage-upload-jobs/{job_id}", func(w http.ResponseWriter, r *http.Request) {
			switch r.Method {
			case http.MethodGet, http.MethodHead:
				tasksHandler.GetNodeImageUploadJob(w, r)
			case http.MethodDelete:
				tasksHandler.CancelNodeImageUploadJob(w, r)
			default:
				notFound(w, r)
			}
		})
		mux.HandleFunc("GET /api/gallery/nodeimage-upload-jobs/{job_id}/events", tasksHandler.StreamNodeImageUploadJobEvents)
		mux.HandleFunc("POST /api/gallery/nodeimage-upload-jobs/{job_id}/cancel", tasksHandler.CancelNodeImageUploadJob)
		mux.HandleFunc("GET /api/download-all", tasksHandler.DownloadAll)
		mux.HandleFunc("POST /api/import", tasksHandler.ImportArchive)

		// Per-image 3-segment route pairs GET/HEAD detail with DELETE item
		mux.HandleFunc("/api/gallery/{image_id}", func(w http.ResponseWriter, r *http.Request) {
			switch r.Method {
			case http.MethodGet, http.MethodHead:
				galleryHandler.Detail(w, r)
			case http.MethodDelete:
				batchHandler.DeleteItem(w, r)
			default:
				notFound(w, r)
			}
		})

		// Prompt snippets CRUD
		mux.HandleFunc("GET /api/prompt-snippets", snippetsHandler.List)
		mux.HandleFunc("POST /api/prompt-snippets", snippetsHandler.Create)
		mux.HandleFunc("POST /api/prompt-snippets/search", snippetsHandler.Search)
		mux.HandleFunc("PATCH /api/prompt-snippets/{snippet_id}", snippetsHandler.Update)
		mux.HandleFunc("DELETE /api/prompt-snippets/{snippet_id}", snippetsHandler.Delete)

		// Image generation, jobs, masks, markups, edits, SSE
		registerMethodPath("/api/generate", http.MethodPost, generateHandler.Generate)
		registerGetHead("/api/generate/jobs", generateHandler.ListJobs)
		mux.HandleFunc("GET /api/generate/jobs/events", generateHandler.StreamJobs)
		registerMethodPath("/api/generate/jobs/history", http.MethodDelete, generateHandler.ClearHistory)
		mux.HandleFunc("/api/generate/{job_id}", func(w http.ResponseWriter, r *http.Request) {
			switch r.Method {
			case http.MethodGet, http.MethodHead:
				generateHandler.GetJob(w, r)
			case http.MethodDelete:
				generateHandler.CancelJob(w, r)
			default:
				methodNotAllowed(w, r, "GET, HEAD, DELETE")
			}
		})
		mux.HandleFunc("GET /api/generate/{job_id}/diagnostics", generateHandler.GetDiagnostics)
		registerMethodPath("/api/generate/{job_id}/mask/restore", http.MethodPost, generateHandler.RestoreMask)
		mux.HandleFunc("GET /api/generate/{job_id}/mask", generateHandler.GetMask)
		registerMethodPath("/api/generate/{job_id}/markup/restore", http.MethodPost, generateHandler.RestoreMarkup)
		mux.HandleFunc("GET /api/generate/{job_id}/markup", generateHandler.GetMarkup)
		mux.HandleFunc("GET /api/generate/{job_id}/events", generateHandler.StreamJob)

		registerMethodPath("/api/edits", http.MethodPost, editsHandler.EditImage)
		registerMethodPath("/api/edits/from-gallery/{image_id}", http.MethodPost, editsHandler.EditFromGallery)

		// Prompt optimizer
		mux.HandleFunc("/api/prompt/optimizer-system-prompt", func(w http.ResponseWriter, r *http.Request) {
			switch r.Method {
			case http.MethodGet, http.MethodHead:
				promptHandler.GetSystemPrompt(w, r)
			case http.MethodPost:
				promptHandler.UpdateSystemPrompt(w, r)
			default:
				methodNotAllowed(w, r, "GET, HEAD, POST")
			}
		})
		registerMethodPath("/api/prompt/optimize", http.MethodPost, promptHandler.Optimize)
		registerMethodPath("/api/prompt/optimizer-health", http.MethodPost, promptHandler.Health)

		// Settings, Presets, Provider Mapping, R2 Health, Overall Config
		mux.HandleFunc("/api/settings", func(w http.ResponseWriter, r *http.Request) {
			switch r.Method {
			case http.MethodGet, http.MethodHead:
				settingsHandler.GetSettings(w, r)
			case http.MethodPost:
				settingsHandler.UpdateSettings(w, r)
			default:
				methodNotAllowed(w, r, "GET, HEAD, POST")
			}
		})
		mux.HandleFunc("/api/settings/overall-config", func(w http.ResponseWriter, r *http.Request) {
			switch r.Method {
			case http.MethodGet, http.MethodHead:
				settingsHandler.GetOverallConfig(w, r)
			case http.MethodPut:
				settingsHandler.UpdateOverallConfig(w, r)
			default:
				methodNotAllowed(w, r, "GET, HEAD, PUT")
			}
		})
		registerMethodPath("/api/settings/presets", http.MethodPost, settingsHandler.CreatePreset)
		registerMethodPath("/api/settings/presets/export", http.MethodPost, settingsHandler.ExportPreset)
		registerMethodPath("/api/settings/presets/import/preview", http.MethodPost, settingsHandler.PreviewImportPresets)
		registerMethodPath("/api/settings/presets/import", http.MethodPost, settingsHandler.ImportPresets)
		registerMethodPath("/api/settings/presets/order", http.MethodPut, settingsHandler.ReorderPresets)
		registerMethodPath("/api/settings/presets/{preset_id}", http.MethodDelete, settingsHandler.DeletePreset)
		registerMethodPath("/api/settings/presets/{preset_id}/activate", http.MethodPost, settingsHandler.ActivatePreset)
		registerMethodPath("/api/settings/presets/{preset_id}/health", http.MethodPost, settingsHandler.CheckPresetHealth)
		registerGetHead("/api/settings/provider-mapping/prompt", settingsHandler.GetProviderMappingPrompt)
		registerMethodPath("/api/settings/provider-mapping/validate", http.MethodPost, settingsHandler.ValidateProviderMapping)
		registerMethodPath("/api/settings/r2/health", http.MethodPost, settingsHandler.CheckR2Health)

		// AI Assistant
		registerMethodPath("/api/assistant/health", http.MethodPost, assistantHandler.Health)
		registerMethodPath("/api/assistant/models", http.MethodPost, assistantHandler.Models)
		registerMethodPath("/api/assistant/prompt/rewrite", http.MethodPost, assistantHandler.RewritePrompt)
		registerMethodPath("/api/assistant/prompt/check", http.MethodPost, assistantHandler.CheckPrompt)
		registerMethodPath("/api/assistant/prompt/variants", http.MethodPost, assistantHandler.PromptVariants)
		registerMethodPath("/api/assistant/generate/recommend-params", http.MethodPost, assistantHandler.RecommendParams)
		registerMethodPath("/api/assistant/jobs/{job_id}/diagnose", http.MethodPost, assistantHandler.DiagnoseJob)
		registerMethodPath("/api/assistant/edit/plan", http.MethodPost, assistantHandler.PlanEdit)
		registerMethodPath("/api/assistant/image/prompt", http.MethodPost, assistantHandler.UploadedImagePrompt)
		registerMethodPath("/api/assistant/image/prompt/optimize", http.MethodPost, assistantHandler.OptimizeUploadedImagePrompt)
		registerMethodPath("/api/assistant/gallery/batch/analyze", http.MethodPost, assistantHandler.BatchAnalyzeGallery)
		registerGetHead("/api/assistant/gallery/batch/analyze/{job_id}", assistantHandler.GetBatchAnalyzeJob)
		registerGetHead("/api/assistant/gallery/batch/analyze/{job_id}/events", assistantHandler.StreamBatchAnalyzeJob)
		registerGetHead("/api/assistant/gallery/{image_id}/metadata", assistantHandler.GetGalleryMetadata)
		registerMethodPath("/api/assistant/gallery/{image_id}/describe", http.MethodPost, assistantHandler.DescribeGalleryImage)
		registerMethodPath("/api/assistant/gallery/{image_id}/prompt", http.MethodPost, assistantHandler.PromptGalleryImage)
		registerMethodPath("/api/assistant/gallery/{image_id}/analyze", http.MethodPost, assistantHandler.AnalyzeGalleryImage)

		// Agent
		mux.HandleFunc("/api/agent/conversations", func(w http.ResponseWriter, r *http.Request) {
			switch r.Method {
			case http.MethodGet, http.MethodHead:
				agentHandler.ListConversations(w, r)
			case http.MethodPost:
				agentHandler.CreateConversation(w, r)
			default:
				methodNotAllowed(w, r, "GET, HEAD, POST")
			}
		})
		mux.HandleFunc("/api/agent/conversations/{conversation_id}", func(w http.ResponseWriter, r *http.Request) {
			switch r.Method {
			case http.MethodGet, http.MethodHead:
				agentHandler.GetConversation(w, r)
			case http.MethodPatch:
				agentHandler.RenameConversation(w, r)
			case http.MethodDelete:
				agentHandler.DeleteConversation(w, r)
			default:
				methodNotAllowed(w, r, "GET, HEAD, PATCH, DELETE")
			}
		})
		registerMethodPath("/api/agent/conversations/{conversation_id}/branch", http.MethodPatch, agentHandler.SelectBranch)
		registerMethodPath("/api/agent/conversations/{conversation_id}/turns", http.MethodPost, agentHandler.StartTurn)
		registerGetHead("/api/agent/turns/{turn_id}", agentHandler.GetTurnStatus)
		registerMethodPath("/api/agent/turns/{turn_id}/cancel", http.MethodPost, agentHandler.CancelTurn)
		registerGetHead("/api/agent/turns/{turn_id}/events", agentHandler.StreamTurnEvents)

		// Metrics
		mux.HandleFunc("GET /api/metrics", metricsHandler.GetMetrics)
		mux.HandleFunc("GET /api/metrics/prometheus", metricsHandler.GetPrometheus)
	}

	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet || r.Method == http.MethodHead {
			p := r.URL.Path
			if p != "/health" && p != "/api" && !strings.HasPrefix(p, "/api/") {
				g.static.ServePath(w, r, p)
				return
			}
		}
		if r.Method != http.MethodGet && r.Method != http.MethodHead {
			// Preserve 405 Method Not Allowed on known method-scoped API paths instead of falling through to 404.
			probe := *r
			for _, method := range []string{http.MethodGet, http.MethodPost, http.MethodPut, http.MethodPatch, http.MethodDelete} {
				probe.Method = method
				_, pattern := mux.Handler(&probe)
				if strings.HasPrefix(pattern, method+" ") {
					methodNotAllowed(w, r, method)
					return
				}
			}
		}
		notFound(w, r)
	})

	mwOpts := []middleware.AccessControlOption{}
	if container.Metrics != nil {
		m := container.Metrics
		mwOpts = append(mwOpts, middleware.WithRequestMetricHook(func(durationMs float64) {
			m.ObserveMs("http.request", durationMs)
		}))
	}

	// Middleware execution order (outer -> inner): BodyLimit -> TextOnlyGZip -> AccessControl -> Mux.
	g.handler = middleware.BodyLimit(cfgStore, mwOpts...)(
		middleware.TextOnlyGZip(middleware.DefaultGZipMinimumSize)(
			middleware.AccessControl(cfgStore, logger, mwOpts...)(mux),
		),
	)
	return g
}

// Handler returns the root HTTP handler wrapped in the complete middleware stack.
func (g *Gateway) Handler() http.Handler {
	return g.handler
}
