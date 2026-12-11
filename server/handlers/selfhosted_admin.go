package handler

import (
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"mime"
	"net"
	"net/http"
	"net/url"
	"registry-backend/drip"
	"registry-backend/ent"
	"registry-backend/ent/schema"
	"registry-backend/mapper"
	"registry-backend/server/implementation"
	drip_services "registry-backend/services/registry"
	"strings"
	"sync"
	"time"

	"github.com/Masterminds/semver/v3"
	"github.com/labstack/echo/v4"
	"golang.org/x/crypto/bcrypt"
	"golang.org/x/time/rate"
)

const (
	SelfhostedAdminPath   = "/selfhosted/admin"
	adminSessionCookie    = "registry_admin_session"
	adminSessionTTL       = 8 * time.Hour
	maxAdminSessions      = 128
	minAdminPasswordBytes = 8
	maxAdminPasswordBytes = 72
)

type selfhostedAdmin struct {
	key          []byte
	verifierKey  []byte
	passwordHash []byte
	origin       string
	secure       bool
	impl         *implementation.DripStrictServerImplementation
	login        *rate.Limiter
	mu           sync.Mutex
	sessions     map[[sha256.Size]byte]time.Time
}

// NewSelfhostedAdminHandler serves only the local management surface. It is
// mounted separately from Firebase authentication and the public CORS policy.
func NewSelfhostedAdminHandler(accessKey, password, verifierKey string, base *url.URL, impl *implementation.DripStrictServerImplementation) (http.Handler, error) {
	if verifierKey != "" && len(verifierKey) < 32 {
		return nil, fmt.Errorf("REGISTRY_NODE_VERIFIER_KEY must be at least 32 bytes")
	}
	a := &selfhostedAdmin{
		impl:        impl,
		verifierKey: []byte(verifierKey),
		login:       rate.NewLimiter(rate.Every(time.Second), 5),
		sessions:    make(map[[sha256.Size]byte]time.Time),
	}
	switch {
	case accessKey != "" && password != "":
		return nil, fmt.Errorf("set only one of REGISTRY_ADMIN_KEY and REGISTRY_ADMIN_PASSWORD")
	case accessKey != "":
		key, err := hex.DecodeString(accessKey)
		if err != nil || len(key) != sha256.Size {
			return nil, fmt.Errorf("REGISTRY_ADMIN_KEY must be a 64-character hexadecimal key")
		}
		a.key = key
	case password != "":
		if len(password) < minAdminPasswordBytes || len(password) > maxAdminPasswordBytes {
			return nil, fmt.Errorf("REGISTRY_ADMIN_PASSWORD must be %d to %d bytes", minAdminPasswordBytes, maxAdminPasswordBytes)
		}
		hash, err := bcrypt.GenerateFromPassword([]byte(password), bcrypt.DefaultCost)
		if err != nil {
			return nil, fmt.Errorf("hash self-hosted admin password: %w", err)
		}
		a.passwordHash = hash
	}
	if a.enabled() {
		if base == nil || base.Hostname() == "" {
			return nil, fmt.Errorf("NODE_PACK_BASE_URL is required for self-hosted administration")
		}
		host := strings.ToLower(base.Hostname())
		if base.Scheme != "https" {
			ip := net.ParseIP(host)
			if base.Scheme != "http" || (host != "localhost" && (ip == nil || !ip.IsLoopback())) {
				return nil, fmt.Errorf("self-hosted administration requires HTTPS outside localhost")
			}
		}
		port := base.Port()
		if port != "" && !(base.Scheme == "https" && port == "443") && !(base.Scheme == "http" && port == "80") {
			host = net.JoinHostPort(host, port)
		} else if strings.Contains(host, ":") {
			host = "[" + host + "]"
		}
		a.origin = base.Scheme + "://" + host
		a.secure = base.Scheme == "https"
	}

	e := echo.New()
	e.Use(func(next echo.HandlerFunc) echo.HandlerFunc {
		return func(c echo.Context) error {
			c.Response().Header().Set("Cache-Control", "no-store")
			return next(c)
		}
	})
	e.GET(SelfhostedAdminPath+"/session", a.sessionStatus)
	e.POST(SelfhostedAdminPath+"/session", a.startSession)
	e.DELETE(SelfhostedAdminPath+"/session", a.endSession)
	e.POST(SelfhostedAdminPath+"/publishers/:publisherId/nodes/:nodeId/versions", a.publishVersion, a.authorize)
	e.POST(SelfhostedAdminPath+"/nodes/:nodeId/versions/:version/comfy-nodes", a.importComfyNodes)
	e.DELETE(SelfhostedAdminPath+"/nodes/:nodeId", a.deleteNode, a.authorize)
	e.DELETE(SelfhostedAdminPath+"/nodes/:nodeId/versions/:version", a.deleteVersion, a.authorize)
	return e, nil
}

type adminSessionStatus struct {
	Authenticated bool `json:"authenticated"`
	Enabled       bool `json:"enabled"`
}

func (a *selfhostedAdmin) enabled() bool {
	return len(a.key) != 0 || len(a.passwordHash) != 0
}

func (a *selfhostedAdmin) validCredential(credential string) bool {
	if len(a.passwordHash) != 0 {
		return len(credential) <= maxAdminPasswordBytes &&
			bcrypt.CompareHashAndPassword(a.passwordHash, []byte(credential)) == nil
	}
	key, err := hex.DecodeString(credential)
	return err == nil && subtle.ConstantTimeCompare(a.key, key) == 1
}

func (a *selfhostedAdmin) sessionStatus(c echo.Context) error {
	return c.JSON(http.StatusOK, adminSessionStatus{
		Authenticated: a.authenticated(c),
		Enabled:       a.enabled(),
	})
}

func (a *selfhostedAdmin) startSession(c echo.Context) error {
	if err := a.checkOrigin(c); err != nil {
		return err
	}
	if !a.login.Allow() {
		return echo.NewHTTPError(http.StatusTooManyRequests, "Try again shortly")
	}
	var request struct {
		AccessKey string `json:"accessKey"`
	}
	if err := decodeAdminJSON(c, &request, 1024); err != nil {
		return err
	}
	if !a.validCredential(request.AccessKey) {
		return echo.NewHTTPError(http.StatusUnauthorized, "Invalid admin credentials")
	}
	var secret [sha256.Size]byte
	if _, err := rand.Read(secret[:]); err != nil {
		return fmt.Errorf("generate self-hosted admin session: %w", err)
	}
	token := base64.RawURLEncoding.EncodeToString(secret[:])
	now := time.Now()
	a.mu.Lock()
	defer a.mu.Unlock()
	for id, expires := range a.sessions {
		if !expires.After(now) {
			delete(a.sessions, id)
		}
	}
	if id, ok := adminSessionID(c); ok {
		delete(a.sessions, id)
	}
	if len(a.sessions) >= maxAdminSessions {
		return echo.NewHTTPError(http.StatusTooManyRequests, "Too many active admin sessions")
	}
	a.sessions[sha256.Sum256([]byte(token))] = now.Add(adminSessionTTL)
	c.SetCookie(a.cookie(token, int(adminSessionTTL/time.Second)))
	return c.JSON(http.StatusOK, adminSessionStatus{Authenticated: true, Enabled: true})
}

func (a *selfhostedAdmin) endSession(c echo.Context) error {
	if err := a.checkOrigin(c); err != nil {
		return err
	}
	if id, ok := adminSessionID(c); ok {
		a.mu.Lock()
		delete(a.sessions, id)
		a.mu.Unlock()
	}
	c.SetCookie(a.cookie("", -1))
	return c.NoContent(http.StatusNoContent)
}

func (a *selfhostedAdmin) cookie(token string, maxAge int) *http.Cookie {
	return &http.Cookie{
		Name:     adminSessionCookie,
		Value:    token,
		Path:     SelfhostedAdminPath,
		HttpOnly: true,
		Secure:   a.secure,
		SameSite: http.SameSiteStrictMode,
		MaxAge:   maxAge,
	}
}

func adminSessionID(c echo.Context) ([sha256.Size]byte, bool) {
	cookie, err := c.Cookie(adminSessionCookie)
	if err != nil || len(cookie.Value) != base64.RawURLEncoding.EncodedLen(sha256.Size) {
		return [sha256.Size]byte{}, false
	}
	return sha256.Sum256([]byte(cookie.Value)), true
}

func (a *selfhostedAdmin) authenticated(c echo.Context) bool {
	id, ok := adminSessionID(c)
	if !ok {
		return false
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	expires, ok := a.sessions[id]
	if ok && !expires.After(time.Now()) {
		delete(a.sessions, id)
		return false
	}
	return ok
}

func (a *selfhostedAdmin) checkOrigin(c echo.Context) error {
	if !a.enabled() {
		return echo.NewHTTPError(http.StatusServiceUnavailable, "Self-hosted administration is disabled")
	}
	if c.Request().Header.Get("Origin") != a.origin {
		return echo.NewHTTPError(http.StatusForbidden, "Use the Registry web origin")
	}
	return nil
}

func (a *selfhostedAdmin) authorize(next echo.HandlerFunc) echo.HandlerFunc {
	return func(c echo.Context) error {
		if !a.enabled() {
			return echo.NewHTTPError(http.StatusServiceUnavailable, "Self-hosted administration is disabled")
		}
		if !a.authenticated(c) {
			return echo.NewHTTPError(http.StatusUnauthorized, "Admin login required")
		}
		if err := a.checkOrigin(c); err != nil {
			return err
		}
		return next(c)
	}
}

func decodeAdminJSON(c echo.Context, target any, limit int64) error {
	contentType, _, err := mime.ParseMediaType(c.Request().Header.Get("Content-Type"))
	if err != nil || contentType != "application/json" {
		return echo.NewHTTPError(http.StatusUnsupportedMediaType, "Use application/json")
	}
	body := http.MaxBytesReader(c.Response(), c.Request().Body, limit)
	defer body.Close()
	decoder := json.NewDecoder(body)
	if err := decoder.Decode(target); err != nil {
		return echo.NewHTTPError(http.StatusBadRequest, "Invalid JSON request")
	}
	if err := decoder.Decode(new(any)); err != io.EOF {
		return echo.NewHTTPError(http.StatusBadRequest, "Expected one JSON object")
	}
	return nil
}

func (a *selfhostedAdmin) publishVersion(c echo.Context) error {
	var body struct {
		Node        drip.Node        `json:"node"`
		NodeVersion drip.NodeVersion `json:"node_version"`
	}
	if err := decodeAdminJSON(c, &body, 1<<20); err != nil {
		return err
	}
	publisherID, nodeID := c.Param("publisherId"), c.Param("nodeId")
	if !mapper.IsValidPublisherID(publisherID) ||
		body.Node.Id == nil || *body.Node.Id != nodeID {
		return echo.NewHTTPError(http.StatusBadRequest, "Invalid publisher or mismatched package ID")
	}
	if err := mapper.ValidateNode(&body.Node); err != nil {
		return echo.NewHTTPError(http.StatusBadRequest, err.Error())
	}
	if body.NodeVersion.Version == nil {
		return echo.NewHTTPError(http.StatusBadRequest, "Version is required")
	}
	if _, err := semver.NewVersion(*body.NodeVersion.Version); err != nil {
		return echo.NewHTTPError(http.StatusBadRequest, "Invalid semantic version")
	}

	ctx := c.Request().Context()
	pub, err := a.impl.Client.Publisher.Get(ctx, publisherID)
	if ent.IsNotFound(err) {
		return echo.NewHTTPError(http.StatusNotFound, "Publisher not found")
	}
	if err != nil {
		return err
	}
	if pub.Status != schema.PublisherStatusTypeActive {
		return echo.NewHTTPError(http.StatusConflict, "Publisher is not active")
	}
	node, err := a.impl.Client.Node.Get(ctx, nodeID)
	if err != nil && !ent.IsNotFound(err) {
		return err
	}
	if node != nil {
		canRestore := node.Status == schema.NodeStatusDeleted && a.impl.RegistryService.SupportsLocalRestore()
		if node.PublisherID != publisherID || (node.Status != schema.NodeStatusActive && !canRestore) {
			return echo.NewHTTPError(http.StatusConflict, "Package is inactive or belongs to another publisher")
		}
	}
	response, err := a.impl.PublishNodeVersion(ctx, drip.PublishNodeVersionRequestObject{
		PublisherId: publisherID,
		NodeId:      nodeID,
		Body: &drip.PublishNodeVersionJSONRequestBody{
			Node:        body.Node,
			NodeVersion: body.NodeVersion,
		},
	})
	if err != nil {
		return err
	}
	return response.VisitPublishNodeVersionResponse(c.Response())
}

func (a *selfhostedAdmin) deleteNode(c echo.Context) error {
	err := a.impl.RegistryService.UnlistSelfhostedNode(c.Request().Context(), a.impl.Client, c.Param("nodeId"))
	if drip_services.IsPermissionError(err) {
		return echo.NewHTTPError(http.StatusConflict, "Banned packages cannot be removed for republication")
	}
	if ent.IsNotFound(err) {
		return echo.NewHTTPError(http.StatusNotFound, "Package not found")
	}
	if err != nil {
		return err
	}
	return c.NoContent(http.StatusNoContent)
}

func (a *selfhostedAdmin) deleteVersion(c echo.Context) error {
	version, err := semver.NewVersion(c.Param("version"))
	if err != nil {
		return echo.NewHTTPError(http.StatusBadRequest, "Invalid semantic version")
	}
	err = a.impl.RegistryService.UnlistSelfhostedVersion(c.Request().Context(), a.impl.Client, c.Param("nodeId"), version.String())
	if ent.IsNotFound(err) {
		return echo.NewHTTPError(http.StatusNotFound, "Version not found")
	}
	if err != nil {
		return err
	}
	return c.NoContent(http.StatusNoContent)
}
