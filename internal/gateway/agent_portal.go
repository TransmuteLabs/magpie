package gateway

import (
	"context"
	"errors"
	"net"
	"net/http"
	"net/http/httputil"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/yetone/magpie/internal/extension"
	sdk "github.com/yetone/magpie/pkg/extension"
)

type AgentPortalTarget struct {
	Endpoint extension.WindowServiceTarget
	Context  context.Context
	Check    func() error
	Admitted func()
	Release  func()
}

type agentPortalResolver func(context.Context, *extension.Manager, string, string) (AgentPortalTarget, error)

var agentPortals struct {
	sync.RWMutex
	resolve agentPortalResolver
}

func RegisterAgentPortalResolver(resolve agentPortalResolver) {
	agentPortals.Lock()
	defer agentPortals.Unlock()
	if resolve == nil || agentPortals.resolve != nil {
		panic("agent portal resolver must have one host owner")
	}
	agentPortals.resolve = resolve
}

func AgentPortalEndpoint(gateway, id string) (string, error) {
	u, err := url.Parse(gateway)
	if err != nil || u.Scheme != "http" || u.User != nil || u.Path != "" || u.RawQuery != "" || u.ForceQuery || u.Fragment != "" ||
		!numericLoopback(u.Hostname()) || u.Port() == "" || !sdk.ValidID(id) {
		return "", errors.New("agent portal requires a numeric HTTP loopback gateway")
	}
	port, err := strconv.Atoi(u.Port())
	if err != nil || port <= 0 || port > 65535 {
		return "", errors.New("agent portal requires an explicit loopback port")
	}
	return AgentURL(gateway, id) + "/native", nil
}

func numericLoopback(host string) bool {
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

func agentPortalPath(path string) (id, resource string, found bool) {
	if rest, ok := strings.CutPrefix(path, AgentPath); ok {
		id, rest, ok = strings.Cut(rest, "/")
		if ok && (rest == "native" || strings.HasPrefix(rest, "native/")) {
			return id, strings.TrimPrefix(rest, "native"), true
		}
	}
	return "", "", false
}

func agentPortalRequest(r *http.Request, gateway, id, resource string) bool {
	expected, err := AgentPortalEndpoint(gateway, id)
	if err != nil {
		return false
	}
	u, err := url.Parse(expected)
	peer, _, peerErr := net.SplitHostPort(r.RemoteAddr)
	if err != nil || peerErr != nil || !numericLoopback(peer) || r.Host != u.Host ||
		r.Method != http.MethodPost || r.TLS != nil || r.URL.IsAbs() || r.URL.RawPath != "" || r.URL.RawQuery != "" || r.URL.ForceQuery ||
		resource == "" || strings.ContainsAny(resource, "%\\") {
		return false
	}
	for _, segment := range strings.Split(strings.TrimPrefix(resource, "/"), "/") {
		if segment == "" || segment == "." || segment == ".." {
			return false
		}
	}
	for name := range r.Header {
		name = strings.ToLower(name)
		if name == "origin" || name == "forwarded" || name == "via" || name == "x-real-ip" || strings.HasPrefix(name, "x-forwarded-") {
			return false
		}
	}
	return true
}

const agentPortalBodyLimit = (16 << 20) + 5

var agentPortalTransport = &http.Transport{
	DialContext:           (&net.Dialer{Timeout: 5 * time.Second}).DialContext,
	ResponseHeaderTimeout: 2 * time.Minute,
	DisableCompression:    true,
	IdleConnTimeout:       30 * time.Second,
}

func (s *Server) agentPortalEntry(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		id, resource, found := agentPortalPath(r.URL.Path)
		if !found {
			next.ServeHTTP(w, r)
			return
		}
		w.Header().Set("Cache-Control", "no-store")
		address := URL()
		if !agentPortalRequest(r, address, id, resource) {
			http.Error(w, "agent portal requires a direct local native request", http.StatusForbidden)
			return
		}
		if r.ContentLength > agentPortalBodyLimit {
			http.Error(w, "agent portal request exceeds its byte limit", http.StatusRequestEntityTooLarge)
			return
		}
		agentPortals.RLock()
		resolve := agentPortals.resolve
		agentPortals.RUnlock()
		if resolve == nil || s.extensions == nil {
			http.Error(w, "agent portal unavailable", http.StatusServiceUnavailable)
			return
		}
		target, err := resolve(r.Context(), s.extensions, id, address)
		if err != nil {
			http.Error(w, "agent portal unavailable", http.StatusServiceUnavailable)
			return
		}
		defer target.Release()
		endpoint, err := url.Parse(target.Endpoint.URL)
		origin, _ := url.Parse(address) // validated by agentPortalRequest
		if err != nil || !sdk.ValidReadyURL(target.Endpoint.URL) || endpoint.Port() == origin.Port() {
			http.Error(w, "agent portal service endpoint invalid", http.StatusBadGateway)
			return
		}
		if target.Check() != nil {
			http.Error(w, "agent portal changed", http.StatusServiceUnavailable)
			return
		}
		request := r.Clone(target.Context)
		request.URL.Path, request.RequestURI = resource, resource
		request.Body = http.MaxBytesReader(w, r.Body, agentPortalBodyLimit)
		agentPortalProxy(endpoint, target).ServeHTTP(w, request)
	})
}

func agentPortalProxy(endpoint *url.URL, target AgentPortalTarget) *httputil.ReverseProxy {
	return &httputil.ReverseProxy{
		Transport: agentPortalTransport,
		Rewrite: func(r *httputil.ProxyRequest) {
			r.SetURL(endpoint)
			r.Out.Header = make(http.Header)
			for _, name := range []string{"Authorization", "X-Api-Key", "Content-Type", "Content-Encoding", "Accept-Encoding",
				"Connect-Protocol-Version", "Connect-Content-Encoding", "Connect-Accept-Encoding", "Connect-Timeout-Ms", "User-Agent"} {
				for _, value := range r.In.Header.Values(name) {
					r.Out.Header.Add(name, value)
				}
			}
			r.Out.Trailer = nil
		},
		ModifyResponse: func(response *http.Response) error {
			if response.StatusCode < 200 || response.StatusCode >= 300 && response.StatusCode < 400 || target.Check() != nil {
				return errors.New("agent portal response is unavailable")
			}
			for name, expected := range map[string]string{
				sdk.HeaderComponentInstance: target.Endpoint.Instance,
				sdk.HeaderComponent:         target.Endpoint.Component,
				sdk.HeaderComponentConfig:   target.Endpoint.ConfigVersion,
			} {
				values := response.Header.Values(name)
				if expected == "" || len(values) != 1 || values[0] != expected {
					return errors.New("agent portal component proof does not match")
				}
				response.Header.Del(name)
				response.Trailer.Del(name)
			}
			for _, name := range []string{"Set-Cookie", "Location", "Access-Control-Allow-Origin", "Access-Control-Allow-Credentials", "Cache-Control"} {
				response.Header.Del(name)
			}
			if target.Admitted != nil {
				target.Admitted()
			}
			return nil
		},
		ErrorHandler: func(w http.ResponseWriter, _ *http.Request, _ error) {
			http.Error(w, "agent portal unavailable", http.StatusBadGateway)
		},
	}
}
