package service

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"path"
	"strings"
	"time"

	browserv1 "github.com/alcounit/browser-controller/apis/browser/v1"
	logctx "github.com/alcounit/browser-controller/pkg/log"
	browserclient "github.com/alcounit/browser-service/pkg/client/browser"
	"github.com/alcounit/selenosis/v2/pkg/auth"
	"github.com/alcounit/selenosis/v2/pkg/ipuuid"
	"github.com/alcounit/selenosis/v2/pkg/jsonrpc"
	"github.com/alcounit/selenosis/v2/pkg/proxy"
	"github.com/alcounit/selenosis/v2/pkg/selenium"
	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
	"github.com/rs/zerolog"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

var (
	ErrMissingCapabilities = errors.New("missing request capabilities")
	ErrReadRequestBody     = errors.New("failed to read request body")
	ErrRequestBodyTooLarge = fmt.Errorf("request body exceeds %d MB", maxRequestBodySize>>20)
	ErrDecodeRequestBody   = errors.New("failed to decode request body")
	ErrCapabilityMatch     = errors.New("cannot match request capabilities")
	ErrInternal            = errors.New("internal server error")
)

const (
	maxRequestBodySize = 1 << 20 // 1 MB
	wdHubPrefix        = "/wd/hub"

	defaultRetryInitialDelay = 100 * time.Millisecond
	defaultRetryMaxDelay     = 500 * time.Millisecond

	devtoolsPathPrefix    = "/devtools"
	devtoolsSessionPrefix = "/devtools/session"

	sidecarContainerName = "seleniferous"
)

type Service struct {
	client browserclient.Client
	config ServiceConfig
}

type ServiceConfig struct {
	Namespace            string
	SidecarPort          string
	BrowserStartTimeout  time.Duration
	SessionCreateTimeout time.Duration
}

type errorKind int

const (
	browserCreate errorKind = iota
	browserEventsStart
	browserStreamClosed
	browserFailed
	browserNotReady
	browserStreamError
	browserContextDone
)

type sessionType string

const (
	sessionTypeSelenium   sessionType = "selenium"
	sessionTypePlaywright sessionType = "playwright"
	sessionTypeMCP        sessionType = "mcp"
	sessionTypeDevtools   sessionType = "devtools"
)

func NewService(client browserclient.Client, config ServiceConfig) *Service {
	return &Service{
		client: client,
		config: config,
	}
}

func (s *Service) sidecarHost(ip string) string {
	return net.JoinHostPort(ip, s.config.SidecarPort)
}

func (s *Service) WebDriverNewSession(rw http.ResponseWriter, req *http.Request) {
	log := logctx.FromContext(req.Context())

	if req.Body == nil {
		log.Err(ErrMissingCapabilities).Msg("empty request body")
		writeErrorResponse(rw, http.StatusBadRequest, selenium.ErrInvalidArgument(ErrMissingCapabilities))
		return
	}
	defer req.Body.Close()

	body, err := readBody(rw, req)
	if err != nil {
		log.Err(err).Msg("failed to read request body")
		if errors.Is(err, ErrRequestBodyTooLarge) {
			writeErrorResponse(rw, http.StatusBadRequest, selenium.ErrInvalidArgument(ErrRequestBodyTooLarge))
			return
		}
		writeErrorResponse(rw, http.StatusBadRequest, selenium.ErrInvalidArgument(ErrReadRequestBody))
		return
	}

	var caps selenium.Capabilities
	if err := json.Unmarshal(body, &caps); err != nil {
		log.Err(err).Msg("failed to decode request body")
		writeErrorResponse(rw, http.StatusBadRequest, selenium.ErrInvalidArgument(ErrDecodeRequestBody))
		return
	}

	processed, err := caps.ProcessCapabilities()
	if err != nil {
		log.Err(err).Msg("failed to process request capabilities")
		writeErrorResponse(rw, http.StatusBadRequest, selenium.ErrInvalidArgument(ErrCapabilityMatch))
		return
	}

	opts := processed.GetSelenosisOptions()

	startedBrowser, ok := s.createBrowser(rw, req, sessionConfig{
		SessionType:      sessionTypeSelenium,
		BrowserName:      processed.GetBrowserName(),
		BrowserVersion:   processed.GetBrowserVersion(),
		SelenosisOptions: opts,
	})

	if !ok {
		return
	}

	log = log.With().
		Dict("Browser", zerolog.Dict().
			Str("ip", startedBrowser.PodIP).
			Str("hostname", startedBrowser.Hostname)).
		Logger()

	log.Info().Msg("proxying session create request")

	reqModifier := func(r *http.Request) {
		r.Header.Set("X-Selenosis-External-URL", externalBaseURL(req).String())
		r.URL = &url.URL{
			Scheme: "http",
			Host:   s.sidecarHost(startedBrowser.PodIP),
			Path:   strings.TrimPrefix(req.URL.Path, wdHubPrefix),
		}
		r.Method = req.Method
		r.Host = r.URL.Host
		r.Body = io.NopCloser(bytes.NewReader(body))
		r.GetBody = func() (io.ReadCloser, error) {
			return io.NopCloser(bytes.NewReader(body)), nil
		}
		r.ContentLength = int64(len(body))

		log.Info().
			Msg("session create request modified")
	}

	rp := proxy.NewHTTPReverseProxy(
		proxy.WithHTTPDialRetry(proxy.DialRetry{
			Timeout:     s.config.SessionCreateTimeout,
			Interval:    defaultRetryInitialDelay,
			MaxInterval: defaultRetryMaxDelay,
		}),
		proxy.WithRequestModifier(reqModifier),
		proxy.WithErrorHandler(createSessionProxyErrorHandler(log, startedBrowser.PodIP)),
	)
	rp.ServeHTTP(rw, req)
}

func (s *Service) WebDriverProxy(rw http.ResponseWriter, req *http.Request) {
	log := logctx.FromContext(req.Context())
	sessionId := chi.URLParam(req, "sessionId")
	if sessionId == "" {
		log.Error().Msg("missing required url param: sessionId")
		writeErrorResponse(rw, http.StatusBadRequest, selenium.ErrInvalidArgument(errors.ErrUnsupported))
		return
	}

	podIp, err := parseSessionID(sessionId)
	if err != nil {
		log.Error().Msg("invalid url param: sessionId")
		writeErrorResponse(rw, http.StatusBadRequest, selenium.ErrInvalidArgument(errors.ErrUnsupported))
		return
	}

	log = log.With().
		Dict("Browser", zerolog.Dict().
			Str("ip", podIp.String())).
		Str("sessionId", sessionId).
		Logger()

	log.Debug().
		Msg("proxying session request")

	host := s.sidecarHost(podIp.String())
	if proxy.IsWebSocketRequest(req) {
		resolver := func(r *http.Request) (*url.URL, error) {
			url := &url.URL{
				Scheme: "ws",
				Host:   host,
				Path:   strings.TrimPrefix(r.URL.Path, wdHubPrefix),
			}

			log.Info().Str("ws_url", url.String()).Msg("resolved websocket target url")
			return url, nil
		}

		log.Info().Msg("proxying websocket request")

		rp := proxy.NewWebSocketReverseProxy(resolver)
		rp.ServeHTTP(rw, req)
		return
	}

	reqModifier := func(r *http.Request) {
		r.Header.Set("X-Selenosis-External-URL", externalBaseURL(req).String())
		r.URL = &url.URL{
			Scheme: "http",
			Host:   host,
			Path:   strings.TrimPrefix(req.URL.Path, wdHubPrefix),
		}
		r.Host = req.Host

		log.Debug().Msg("session proxy request modified")
	}

	rp := proxy.NewHTTPReverseProxy(
		proxy.WithRequestModifier(reqModifier),
		proxy.WithErrorHandler(sessionProxyErrorHandler(log, sessionId)),
	)
	rp.ServeHTTP(rw, req)
}

func (s *Service) WebDriverStatus(rw http.ResponseWriter, req *http.Request) {
	log := logctx.FromContext(req.Context())

	var status selenium.Status
	status.Set("service started", true)

	log.Info().Msg("service status")

	raw, err := json.Marshal(&status)
	if err != nil {
		log.Err(err).Msg("failed to encode response body")
		rw.WriteHeader(http.StatusInternalServerError)
		return
	}

	rw.Header().Set("Content-Type", "application/json")
	rw.Write(raw)
}

func (s *Service) PlaywrightConnect(rw http.ResponseWriter, req *http.Request) {
	log := logctx.FromContext(req.Context())

	name := chi.URLParam(req, "name")
	version := chi.URLParam(req, "version")
	if name == "" || version == "" {
		log.Error().Str("name", name).Str("version", version).Msg("missing required url params: name or version")
		http.Error(rw, fmt.Sprintf("missing required url param: name=%s version=%s", name, version), http.StatusNotFound)
		return
	}

	opts, err := parseSelenosisOptions(req.URL.Query(), defaultParseLimits())
	if err != nil {
		log.Err(err).Msg("failed to parse selenosis options from query parameters")
		http.Error(rw, err.Error(), http.StatusBadRequest)
		return
	}

	startedBrowser, ok := s.createBrowser(rw, req, sessionConfig{
		SessionType:      sessionTypePlaywright,
		BrowserName:      name,
		BrowserVersion:   version,
		SelenosisOptions: opts,
	})
	if !ok {
		return
	}

	rawQuery := browserQuery(req.URL)

	resolver := func(r *http.Request) (*url.URL, error) {
		return &url.URL{
			Scheme:   "ws",
			Host:     net.JoinHostPort(startedBrowser.PodIP, s.config.SidecarPort),
			Path:     path.Join("/playwright", startedBrowser.SessionUUID.String()),
			RawQuery: rawQuery,
		}, nil
	}

	log.Info().
		Dict("Browser", zerolog.Dict().
			Str("ip", startedBrowser.PodIP).
			Str("hostname", startedBrowser.Hostname)).
		Msg("proxying playwright request")

	rp := proxy.NewWebSocketReverseProxy(resolver,
		proxy.WithWSDialRetry(proxy.DialRetry{
			Timeout:     s.config.SessionCreateTimeout,
			Interval:    defaultRetryInitialDelay,
			MaxInterval: defaultRetryMaxDelay,
		}),
	)
	rp.ServeHTTP(rw, req)
}

func (s *Service) DevToolsConnect(rw http.ResponseWriter, req *http.Request) {
	log := logctx.FromContext(req.Context())

	name := chi.URLParam(req, "name")
	version := chi.URLParam(req, "version")
	if name == "" || version == "" {
		log.Error().Str("name", name).Str("version", version).Msg("missing required url params: name or version")
		http.Error(rw, fmt.Sprintf("missing required url param: name=%s version=%s", name, version), http.StatusNotFound)
		return
	}

	opts, err := parseSelenosisOptions(req.URL.Query(), defaultParseLimits())
	if err != nil {
		log.Err(err).Msg("failed to parse selenosis options from query parameters")
		http.Error(rw, err.Error(), http.StatusBadRequest)
		return
	}

	startedBrowser, ok := s.createBrowser(rw, req, sessionConfig{
		SessionType:      sessionTypeDevtools,
		BrowserName:      name,
		BrowserVersion:   version,
		SelenosisOptions: opts,
	})
	if !ok {
		return
	}

	log.Info().
		Dict("Browser", zerolog.Dict().
			Str("ip", startedBrowser.PodIP).
			Str("hostname", startedBrowser.Hostname)).
		Msg("proxying devtools request")

	s.proxyDevtools(rw, req, devtoolsPathPrefix, startedBrowser.PodIP, startedBrowser.SessionUUID.String(),
		chi.URLParam(req, "*"), browserQuery(req.URL), proxy.DialRetry{
			Timeout:     s.config.SessionCreateTimeout,
			Interval:    defaultRetryInitialDelay,
			MaxInterval: defaultRetryMaxDelay,
		})
}

func (s *Service) DevToolsAttach(rw http.ResponseWriter, req *http.Request) {
	log := logctx.FromContext(req.Context())
	sessionId := chi.URLParam(req, "sessionId")
	if sessionId == "" {
		log.Error().Msg("missing required url param: sessionId")
		http.Error(rw, "missing required url param: sessionId", http.StatusBadRequest)
		return
	}

	podIp, err := parseSessionID(sessionId)
	if err != nil {
		log.Error().Str("sessionId", sessionId).Msg("invalid url param: sessionId")
		http.Error(rw, "invalid url param: sessionId, expected /devtools/session/{sessionId}/...", http.StatusBadRequest)
		return
	}

	log = log.With().
		Dict("Browser", zerolog.Dict().
			Str("ip", podIp.String())).
		Str("sessionId", sessionId).
		Logger()

	s.proxyDevtools(rw, req.WithContext(logctx.IntoContext(req.Context(), log)), devtoolsSessionPrefix, podIp.String(), sessionId,
		chi.URLParam(req, "*"), req.URL.RawQuery, proxy.DialRetry{})
}

func (s *Service) proxyDevtools(rw http.ResponseWriter, req *http.Request, prefix, podIP, sessionId, tail, rawQuery string, retry proxy.DialRetry) {
	log := logctx.FromContext(req.Context())

	sessionPath := path.Join(prefix, sessionId)
	targetPath := path.Join(sessionPath, tail)
	if targetPath != sessionPath && !strings.HasPrefix(targetPath, sessionPath+"/") {
		log.Error().Str("path", req.URL.Path).Msg("devtools path escapes the session prefix")
		http.Error(rw, "invalid devtools path", http.StatusBadRequest)
		return
	}

	target := &url.URL{
		Host:     s.sidecarHost(podIP),
		Path:     targetPath,
		RawQuery: rawQuery,
	}

	if proxy.IsWebSocketRequest(req) {
		target.Scheme = "ws"
		resolver := func(r *http.Request) (*url.URL, error) {
			log.Info().Str("ws_url", target.String()).Msg("resolved websocket target url")
			return target, nil
		}

		log.Info().Msg("proxying devtools websocket request")

		rp := proxy.NewWebSocketReverseProxy(resolver, proxy.WithWSDialRetry(retry))
		rp.ServeHTTP(rw, req)
		return
	}

	target.Scheme = "http"
	reqModifier := func(r *http.Request) {
		r.Header.Set("X-Selenosis-External-URL", externalBaseURL(req).String())
		r.URL = target
		r.Method = req.Method
		r.Host = target.Host

		log.Info().Msg("devtools http request modified")
	}

	log.Info().Msg("proxying devtools http request")

	rp := proxy.NewHTTPReverseProxy(
		proxy.WithHTTPDialRetry(retry),
		proxy.WithRequestModifier(reqModifier),
		proxy.WithErrorHandler(routeHTTPProxyErrorHandler(log, sessionId)),
	)
	rp.ServeHTTP(rw, req)
}

func browserQuery(u *url.URL) string {
	query := u.Query()
	size := len(query)
	if len(dropSelenosisOptions(query)) == size {
		return u.RawQuery
	}
	return query.Encode()
}

func (s *Service) RouteHTTP(rw http.ResponseWriter, req *http.Request) {
	log := logctx.FromContext(req.Context())

	sessionId := chi.URLParam(req, "sessionId")
	if sessionId == "" {
		log.Error().Msg("missing required url param: sessionId")
		http.Error(rw, "missing required url param: sessionId", http.StatusBadRequest)
		return
	}

	rest := chi.RouteContext(req.Context()).RoutePath
	if rest == "" || rest == "/" {
		log.Error().Msg("missing required url param: path after sessionId is required")
		http.Error(rw, "missing required url param: path after sessionId is required", http.StatusBadRequest)
		return
	}

	podIp, err := parseSessionID(sessionId)
	if err != nil {
		log.Error().Msg("invalid url param: sessionId")
		http.Error(rw, "invalid url param: sessionId", http.StatusBadRequest)
		return
	}

	log = log.With().
		Dict("Browser", zerolog.Dict().
			Str("ip", podIp.String())).
		Str("sessionId", sessionId).
		Logger()

	reqModifier := func(r *http.Request) {
		r.URL.Scheme = "http"
		r.URL.Host = s.sidecarHost(podIp.String())
		r.URL.Path = path.Clean(req.URL.Path)

		log.Info().Msg("http proxy request modified")
	}

	log.Info().Msg("proxying http proxy request")

	rp := proxy.NewHTTPReverseProxy(
		proxy.WithRequestModifier(reqModifier),
		proxy.WithErrorHandler(routeHTTPProxyErrorHandler(log, sessionId)),
	)
	rp.ServeHTTP(rw, req)
}

func (s *Service) MCPServe(rw http.ResponseWriter, req *http.Request) {
	log := logctx.FromContext(req.Context())

	sessionId := req.Header.Get("Mcp-Session-Id")
	if sessionId == "" && req.Method == http.MethodPost {

		name := req.URL.Query().Get("browser")
		version := req.URL.Query().Get("version")
		if name == "" || version == "" {
			log.Error().Str("browser", name).Str("version", version).Msg("missing required query params: browser or version")
			jsonrpc.WriteError(rw, http.StatusBadRequest, jsonrpc.InvalidParams, "Bad Request: browser and version query params are required")
			return
		}

		var body []byte
		if req.Body != nil {
			defer req.Body.Close()
			var err error
			if body, err = readBody(rw, req); err != nil {
				log.Err(err).Msg("failed to read request body")
				if errors.Is(err, ErrRequestBodyTooLarge) {
					jsonrpc.WriteError(rw, http.StatusBadRequest, jsonrpc.InvalidRequest, "Bad Request: "+err.Error())
					return
				}
				jsonrpc.WriteError(rw, http.StatusBadRequest, jsonrpc.InvalidParams, "Bad Request: failed to read body")
				return
			}
		}

		selenosisOpts, err := parseSelenosisOptions(req.URL.Query(), defaultParseLimits())
		if err != nil {
			log.Err(err).Msg("failed to parse selenosis options from query parameters")
			jsonrpc.WriteError(rw, http.StatusBadRequest, jsonrpc.InvalidParams, "Bad Request: "+err.Error())
			return
		}

		startedBrowser, ok := s.createBrowser(rw, req, sessionConfig{
			SessionType:      sessionTypeMCP,
			BrowserName:      name,
			BrowserVersion:   version,
			SelenosisOptions: selenosisOpts,
		})
		if !ok {
			return
		}

		host := s.sidecarHost(startedBrowser.PodIP)

		log.Info().
			Dict("Browser", zerolog.Dict().
				Str("ip", startedBrowser.PodIP).
				Str("hostname", startedBrowser.Hostname)).
			Msg("proxying mcp initialize request")

		rawQuery := dropMcpOptions(req.URL.Query())

		reqModifier := func(r *http.Request) {
			r.URL = &url.URL{
				Scheme:   "http",
				Host:     host,
				Path:     "/mcp",
				RawQuery: rawQuery,
			}
			r.Host = host
			r.Body = io.NopCloser(bytes.NewReader(body))
			r.GetBody = func() (io.ReadCloser, error) {
				return io.NopCloser(bytes.NewReader(body)), nil
			}
			r.ContentLength = int64(len(body))
		}

		rp := proxy.NewHTTPReverseProxy(
			proxy.WithHTTPDialRetry(proxy.DialRetry{
				Timeout:     s.config.SessionCreateTimeout,
				Interval:    defaultRetryInitialDelay,
				MaxInterval: defaultRetryMaxDelay,
			}),
			proxy.WithRequestModifier(reqModifier),
			proxy.WithErrorHandler(mcpInitProxyErrorHandler(log, startedBrowser.PodIP)),
		)
		rp.ServeHTTP(rw, req)
		return
	}

	if sessionId == "" {
		log.Error().Msg("missing Mcp-Session-Id header")
		jsonrpc.WriteError(rw, http.StatusBadRequest, jsonrpc.InvalidParams, "Bad Request: Mcp-Session-Id header is required")
		return
	}

	podIp, err := parseSessionID(sessionId)
	if err != nil {
		log.Error().Str("mcpSessionId", sessionId).Msg("invalid Mcp-Session-Id")
		jsonrpc.WriteError(rw, http.StatusBadRequest, jsonrpc.InvalidParams, "Bad Request: invalid Mcp-Session-Id")
		return
	}

	host := s.sidecarHost(podIp.String())

	log.Info().Dict("Browser", zerolog.Dict().
		Str("ip", podIp.String())).
		Str("sessionId", sessionId).
		Msg("proxying mcp request")

	rawQuery := dropMcpOptions(req.URL.Query())

	reqModifier := func(r *http.Request) {
		r.URL = &url.URL{
			Scheme:   "http",
			Host:     host,
			Path:     "/mcp",
			RawQuery: rawQuery,
		}
		r.Host = host
	}

	rp := proxy.NewHTTPReverseProxy(
		proxy.WithRequestModifier(reqModifier),
		proxy.WithErrorHandler(mcpProxyErrorHandler(log, podIp.String())),
	)
	rp.ServeHTTP(rw, req)
}

type sessionConfig struct {
	SessionType      sessionType
	BrowserName      string
	BrowserVersion   string
	SelenosisOptions map[string]any
}

type started struct {
	PodIP       string
	Hostname    string
	SessionUUID uuid.UUID
}

func (s *Service) createBrowser(rw http.ResponseWriter, req *http.Request, cfg sessionConfig) (started, bool) {
	log := logctx.FromContext(req.Context())

	hostname := uuid.NewString()

	template := &browserv1.Browser{
		ObjectMeta: metav1.ObjectMeta{
			Name: hostname,
		},
		Spec: browserv1.BrowserSpec{
			BrowserName:    cfg.BrowserName,
			BrowserVersion: cfg.BrowserVersion,
		},
	}

	opts, err := parseSelenosisOptionsMap(cfg.SelenosisOptions)
	if err != nil {
		log.Err(err).Msg("failed to parse selenosis options")
		http.Error(rw, err.Error(), http.StatusBadRequest)
		return started{}, false
	}

	setOwnerEnv(req.Context(), &opts)

	setSelenosisLabels(template, opts.Labels)
	setSelenosisAnnotations(template, opts.Annotations)
	setSelenosisOptions(template, opts.Containers)

	setOwnerReference(req.Context(), template)
	setHubLabel(req, template)
	setSessionTypeAnnotation(template, cfg.SessionType)

	log = log.With().
		Dict("Browser", zerolog.Dict().
			Str("hostname", hostname).
			Str("type", template.Spec.BrowserName).
			Str("version", template.Spec.BrowserVersion)).
		Logger()

	ctx, cancel := context.WithTimeout(req.Context(), s.config.BrowserStartTimeout)
	defer cancel()

	podIP, waitErr := s.createBrowserAndWait(ctx, log, template)
	if waitErr != nil {
		writeError(rw, cfg.SessionType, waitErr)
		return started{}, false
	}

	podIp := net.ParseIP(podIP)
	if podIp == nil {
		log.Err(fmt.Errorf("invalid pod IP: %s", podIP)).Msg("failed to parse pod IP")
		http.Error(rw, "failed to get browser IP", http.StatusInternalServerError)
		return started{}, false
	}

	sessionUUID, err := ipuuid.IPToUUID(podIp)
	if err != nil {
		log.Err(err).Str("podIP", podIP).Msg("failed to convert IP to UUID")
		http.Error(rw, "failed to convert IP to UUID", http.StatusInternalServerError)
		return started{}, false
	}

	return started{
		PodIP:       podIP,
		Hostname:    hostname,
		SessionUUID: sessionUUID,
	}, true
}

func (s *Service) createBrowserAndWait(ctx context.Context, logger zerolog.Logger, template *browserv1.Browser) (string, *browserError) {
	logger.Info().Msg("creating browser resource")

	stream, err := s.client.Events(ctx, s.config.Namespace, browserclient.WithName(template.GetName()))
	if err != nil {
		logger.Err(err).Msg("failed to start browser event stream")
		return "", &browserError{kind: browserEventsStart, err: err}
	}
	defer stream.Close()

	if _, err := s.client.Create(ctx, s.config.Namespace, template); err != nil {
		logger.Err(err).Msg("failed to create browser resource")
		return "", &browserError{kind: browserCreate, err: err}
	}

	logger.Info().Msg("waiting for browser to become ready")

	var last *browserv1.Browser

	for {
		select {
		case event, ok := <-stream.Events():
			if !ok {
				logger.Error().Msg("browser event stream closed unexpectedly")
				return "", &browserError{kind: browserStreamClosed}
			}

			if event.Browser == nil {
				logger.Warn().Msg("received browser event with nil browser")
				continue
			}

			last = event.Browser

			switch event.Browser.Status.Phase {
			case "Failed":
				err := browserFailure(event.Browser)
				logger.Error().Err(err).
					Str("statusReason", event.Browser.Status.Reason).
					Str("statusMessage", event.Browser.Status.Message).
					Msg("browser failed to start")
				return "", &browserError{kind: browserFailed, err: err}

			case "Running":
				podIP := event.Browser.Status.PodIP
				if podIP == "" {
					logger.Debug().Msg("browser pod has no IP yet, waiting for next event")
					continue
				}

				if !isContainerRunning(event.Browser, sidecarContainerName) {
					logger.Debug().Msg("seleniferous container is not running yet, waiting for next event")
					continue
				}
				logger.Info().Msg("browser successfully started")
				return podIP, nil
			}

		case err, ok := <-stream.Errors():
			if !ok {
				logger.Error().Msg("browser error stream closed unexpectedly")
				return "", &browserError{kind: browserStreamClosed}
			}

			if err != nil {
				logger.Err(err).Msg("browser event stream error")
				return "", &browserError{kind: browserStreamError, err: err}
			}

		case <-ctx.Done():
			if errors.Is(ctx.Err(), context.DeadlineExceeded) {
				err := notReadyError(last, s.config.BrowserStartTimeout)
				logger.Error().Err(err).Msg("browser did not become ready in time")
				return "", &browserError{kind: browserNotReady, err: err}
			}

			logger.Info().Msg("client cancelled, stopping browser event stream")
			return "", &browserError{kind: browserContextDone}
		}
	}
}

func readBody(rw http.ResponseWriter, req *http.Request) ([]byte, error) {
	body, err := io.ReadAll(http.MaxBytesReader(rw, req.Body, maxRequestBodySize))
	if err != nil {
		var tooLarge *http.MaxBytesError
		if errors.As(err, &tooLarge) {
			return nil, ErrRequestBodyTooLarge
		}
		return nil, err
	}
	return body, nil
}

func parseSessionID(sessionId string) (net.IP, error) {
	uid, err := uuid.Parse(sessionId)
	if err != nil {
		return nil, err
	}
	return ipuuid.UUIDToIP(uid), nil
}

func setOwnerReference(ctx context.Context, template *browserv1.Browser) {
	owner, ok := auth.OwnerFrom(ctx)
	if ok {
		if template.ObjectMeta.Labels == nil {
			template.ObjectMeta.Labels = map[string]string{}
		}
		template.ObjectMeta.Labels[browserv1.SelenosisOwnerLabelKey] = owner.Name
	}
}

func setOwnerEnv(ctx context.Context, opts *selenosisOptions) {
	for _, container := range opts.Containers {
		delete(container.Env, auth.OwnerEnv)
	}

	owner, ok := auth.OwnerFrom(ctx)
	if !ok {
		return
	}

	if opts.Containers == nil {
		opts.Containers = map[string]containerOption{}
	}
	sidecar := opts.Containers[sidecarContainerName]
	if sidecar.Env == nil {
		sidecar.Env = map[string]string{}
	}
	sidecar.Env[auth.OwnerEnv] = owner.Name
	opts.Containers[sidecarContainerName] = sidecar
}

func writeErrorResponse(rw http.ResponseWriter, status int, err *selenium.SeleniumError) {
	selenium.WriteError(rw, status, err)
}

func externalBaseURL(r *http.Request) *url.URL {
	proto := r.Header.Get("X-Forwarded-Proto")
	if proto == "" {
		if r.TLS != nil {
			proto = "https"
		} else {
			proto = "http"
		}
	}

	host := r.Header.Get("X-Forwarded-Host")
	if host == "" {
		host = r.Host
	}

	return &url.URL{
		Scheme: proto,
		Host:   host,
	}
}

func setHubLabel(req *http.Request, template *browserv1.Browser) {
	hostname := req.Header.Get("X-Selenosis-Hostname")
	if hostname == "" {
		return
	}

	if template.ObjectMeta.Labels == nil {
		template.ObjectMeta.Labels = map[string]string{}
	}

	template.ObjectMeta.Labels[browserv1.SelenosisHubLabelKey] = hostname
}

func setSessionTypeAnnotation(template *browserv1.Browser, sessionType sessionType) {
	if template.ObjectMeta.Annotations == nil {
		template.ObjectMeta.Annotations = map[string]string{}
	}

	template.ObjectMeta.Annotations[browserv1.SelenosisSessionTypeAnnotationKey] = string(sessionType)
}

func isContainerRunning(browser *browserv1.Browser, name string) bool {
	if browser == nil {
		return false
	}
	for i := range browser.Status.ContainerStatuses {
		if browser.Status.ContainerStatuses[i].Name == name {
			return browser.Status.ContainerStatuses[i].State.Running != nil
		}
	}
	return false
}
