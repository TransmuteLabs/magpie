package gateway

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"log"
	"net/http"
	"strings"
	"time"

	"github.com/yetone/magpie/internal/access"
	"github.com/yetone/magpie/internal/extension"
	"github.com/yetone/magpie/internal/pluginrt"
	"github.com/yetone/magpie/internal/protocolext"
	"github.com/yetone/magpie/internal/provider"
	sdk "github.com/yetone/magpie/pkg/protocolext"
)

const protocolBodyLimit = 16 << 20

func protocolRequestLimits(limits requestLimits) requestLimits {
	if limits.body <= 0 || limits.body > protocolBodyLimit {
		limits.body = protocolBodyLimit
	}
	return limits
}

func NewWithProtocols(registry *sdk.Registry) (*Server, error) {
	host, err := protocolext.New(registry, protocolPathReserved)
	if err != nil {
		return nil, err
	}
	server := newServer(nil, pluginrt.ProcessRuntime().RoutingCatalog())
	server.protocols = host
	return server, nil
}

func protocolPathReserved(endpoint string) bool {
	if ClientPath(endpoint) {
		return true
	}
	for _, prefix := range []string{"/api", "/_magpie", "/agent"} {
		if endpoint == prefix || strings.HasPrefix(endpoint, prefix+"/") {
			return true
		}
	}
	return strings.HasPrefix(endpoint, "/wsl-")
}

type protocolRegistryCtx struct{}

type protocolReadStartCtx struct{}

type protocolBinding struct {
	server *Server
	host   *protocolext.Host
	err    error
}

type protocolHostCache struct {
	registry *sdk.Registry
	host     *protocolext.Host
}

func (server *Server) protocolHost(ctx context.Context) (*protocolext.Host, error) {
	if server.protocols != nil || server.extensions == nil {
		return server.protocols, nil
	}
	registry, err := server.extensions.ProtocolsContext(ctx)
	if err != nil {
		return nil, err
	}
	if cached := server.protocolCache.Load(); cached != nil && cached.registry == registry {
		return cached.host, nil
	}
	host, err := protocolext.New(registry, protocolPathReserved)
	if err != nil {
		return nil, err
	}
	server.protocolCache.Store(&protocolHostCache{registry: registry, host: host})
	return host, nil
}

func (server *Server) withProtocolRegistry(next http.Handler) http.Handler {
	if server.protocols == nil && server.extensions == nil {
		return next
	}
	return http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		binding := protocolBinding{server: server}
		// Classify the path lanGuard can expose, without changing the
		// request or applying agent identity ahead of the listener guards.
		if !protocolPathReserved(takeAgentPath(request).URL.Path) {
			binding.host, binding.err = server.protocolHost(request.Context())
		}
		ctx := context.WithValue(request.Context(), protocolRegistryCtx{}, binding)
		next.ServeHTTP(writer, request.WithContext(ctx))
	})
}

func registeredProtocolRequest(request *http.Request) bool {
	binding, _ := request.Context().Value(protocolRegistryCtx{}).(protocolBinding)
	return binding.host.ClientPath(request.URL.Path)
}

func (server *Server) protocolEntry(next http.Handler) http.Handler {
	if server.protocols == nil && server.extensions == nil {
		return next
	}
	return http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		if protocolPathReserved(request.URL.Path) {
			next.ServeHTTP(writer, request)
			return
		}
		binding, _ := request.Context().Value(protocolRegistryCtx{}).(protocolBinding)
		if binding.server != server {
			host, err := server.protocolHost(request.Context())
			binding = protocolBinding{server: server, host: host, err: err}
		}
		if binding.err != nil {
			writeError(writer, provider.Chat, http.StatusServiceUnavailable, "extension catalog is unavailable")
			return
		}
		inbound, found := binding.host.Lookup(request.URL.Path)
		if !found {
			next.ServeHTTP(writer, request)
			return
		}
		if server.extensions != nil {
			request = request.WithContext(extension.WithInboundLease(request.Context()))
		}
		inbound = sdk.Bind(inbound, request.Context())
		if inbound == nil {
			writeError(writer, provider.Chat, http.StatusBadGateway, "protocol adapter did not bind this request")
			return
		}
		began, _ := request.Context().Value(protocolReadStartCtx{}).(time.Time)
		if began.IsZero() {
			began = time.Now()
		}
		reply := inbound.Reply(writer)
		cancelCall := func() {}
		defer func() {
			defer cancelCall()
			if err := reply.Finish(request.Context().Err()); err != nil && request.Context().Err() == nil {
				log.Printf("protocol adapter %s finished with an error", inbound.ID())
			}
		}()
		errorProtocol := provider.Chat
		canonicalTool := false
		refuse := func(status int, message string) {
			if canonicalTool {
				reply.Header().Set("Content-Type", "application/json")
				reply.WriteHeader(status)
				_ = json.NewEncoder(reply).Encode(map[string]any{"jsonrpc": "2.0", "id": 1, "error": map[string]any{"code": -32603, "message": message}})
				return
			}
			writeError(reply, errorProtocol, status, message)
		}
		if request.URL.RawPath != "" {
			refuse(http.StatusBadRequest, "protocol endpoint requires its literal path")
			return
		}
		if request.Method != http.MethodPost {
			reply.Header().Set("Allow", http.MethodPost)
			refuse(http.StatusMethodNotAllowed, "protocol endpoint requires POST")
			return
		}
		body, status, err := readBoundedRequestBody(writer, request, protocolRequestLimits(server.requestLimits))
		if err != nil {
			refuse(status, "could not read bounded protocol request")
			return
		}
		codecHeaders := request.Header.Clone()
		codecHeaders.Del(AccountHeader)
		decoded, err := inbound.Decode(request.Context(), codecHeaders, body)
		if err != nil {
			status, message := http.StatusBadRequest, "invalid protocol request"
			var public *sdk.Error
			if errors.As(err, &public) {
				if public.Status >= 400 && public.Status <= 599 {
					status = public.Status
				}
				message = public.Message
			}
			refuse(status, message)
			return
		}
		if request.Context().Err() != nil {
			return
		}
		if decoded.Timeout < 0 {
			refuse(http.StatusBadGateway, "adapter produced an invalid timeout")
			return
		}
		if decoded.Timeout > 0 {
			ctx, cancel := context.WithDeadline(request.Context(), began.Add(decoded.Timeout))
			cancelCall = cancel
			request = request.WithContext(ctx)
			if ctx.Err() != nil {
				refuse(http.StatusGatewayTimeout, "protocol request deadline expired")
				return
			}
		}
		if contextual, ok := reply.(interface{ SetContext(context.Context) }); ok {
			contextual.SetContext(request.Context())
		}
		switch decoded.Protocol {
		case sdk.Chat, sdk.Responses, sdk.Messages, sdk.Anthropic, sdk.Gemini, sdk.Models, sdk.AccountOperation:
			if refuseKeySurface(reply, request, true, false) {
				return
			}
		case sdk.Tool:
			if refuseKeySurface(reply, request, false, true) {
				return
			}
		}
		if decoded.Protocol == sdk.AccountOperation {
			if err := server.protocolAccountOperation(reply, request, inbound, decoded); err != nil {
				reply.Header().Set("X-Should-Retry", "false")
				refuse(http.StatusForbidden, "native account operation is unavailable for the current binding")
			}
			return
		}
		if decoded.AccountOperation != "" {
			refuse(http.StatusBadGateway, "adapter produced an unexpected native account operation")
			return
		}
		method, target := http.MethodPost, "/v1/chat/completions"
		switch decoded.Protocol {
		case sdk.Chat, sdk.Responses, sdk.Messages, sdk.Anthropic, sdk.Gemini:
			if !json.Valid(decoded.Body) || len(decoded.Body) > protocolBodyLimit {
				refuse(http.StatusBadGateway, "adapter produced an invalid chat request")
				return
			}
			switch decoded.Protocol {
			case sdk.Responses:
				target = "/v1/responses"
				errorProtocol = provider.Responses
			case sdk.Messages, sdk.Anthropic:
				target = "/v1/messages"
				errorProtocol = provider.Anthropic
			case sdk.Gemini:
				var value struct {
					Model  string `json:"model"`
					Stream bool   `json:"stream"`
				}
				if json.Unmarshal(decoded.Body, &value) != nil || !validProtocolModel(value.Model) {
					refuse(http.StatusBadGateway, "adapter produced an invalid Gemini model")
					return
				}
				target = "/v1beta/models/" + value.Model + ":generateContent"
				if value.Stream {
					target = "/v1beta/models/" + value.Model + ":streamGenerateContent"
				}
				errorProtocol = provider.Gemini
			}
		case sdk.Models:
			if !inbound.Contract().Has(sdk.ModelDiscovery) || len(decoded.Body) != 0 {
				refuse(http.StatusBadGateway, "adapter did not declare a valid catalog operation")
				return
			}
			method, target = http.MethodGet, "/v1/models"
		case sdk.Tool:
			canonicalTool = true
			var err error
			decoded.Body, err = server.protocolToolBody(request, inbound, decoded.Body)
			if err != nil {
				refuse(http.StatusBadGateway, "native module tool dispatch is unavailable")
				return
			}
			target = ToolsMCPPath
		default:
			refuse(http.StatusBadGateway, "adapter produced an unsupported wire request")
			return
		}
		if len(decoded.Metadata) > 64<<10 || len(decoded.Metadata) > 0 && !json.Valid(decoded.Metadata) ||
			len(decoded.RequestID) > 256 || strings.ContainsAny(decoded.RequestID, "\r\n\x00") {
			refuse(http.StatusBadGateway, "adapter produced invalid request metadata")
			return
		}
		if err := sdk.ValidateExecutor(decoded.Executor, decoded.Protocol); err != nil ||
			decoded.Executor != "" && !inbound.Contract().Has(sdk.ExecutorBinding) {
			refuse(http.StatusBadGateway, "adapter produced an unnegotiated executor constraint")
			return
		}
		executorContext, err := extension.WithExecutorPolicy(request.Context(), decoded.Executor)
		if err != nil {
			refuse(http.StatusBadGateway, "native request has no owned module executor")
			return
		}
		normalized := request.Clone(executorContext)
		if len(decoded.Metadata) > 0 || decoded.RequestID != "" {
			owner, _, _ := strings.Cut(inbound.ID(), ":")
			normalized = normalized.WithContext(extension.WithRequestMetadata(normalized.Context(),
				extension.RequestMetadata{Plugin: owner, RequestID: decoded.RequestID, CallerID: extension.CallerIDFrom(request.Context()), Value: decoded.Metadata}))
		}
		normalized.Method = method
		normalized.URL.Path, normalized.URL.RawPath, normalized.URL.RawQuery = target, "", ""
		normalized.RequestURI = normalized.URL.RequestURI()
		normalized.Body = io.NopCloser(bytes.NewReader(decoded.Body))
		normalized.ContentLength = int64(len(decoded.Body))
		normalized.GetBody = nil
		normalized.TransferEncoding = nil
		normalized.Trailer = nil
		normalized.Header = make(http.Header)
		keptHeaders := append([]string{"User-Agent", "Authorization", "X-Api-Key", "X-Goog-Api-Key", PagePortHeader, AccountHeader}, forwardHeaders...)
		keptHeaders = append(keptHeaders, sessionHeaders...)
		for _, name := range keptHeaders {
			if values := request.Header.Values(name); len(values) > 0 {
				normalized.Header[http.CanonicalHeaderKey(name)] = append([]string(nil), values...)
			}
		}
		session := sessionOf(request.Header)
		if session == "" {
			session = boundedSession(decoded.Session)
		}
		if session != "" {
			normalized.Header.Set(SessionHeader, session)
			if original, ok := normalized.Context().Value(callerCtx{}).(caller); ok {
				original.session = session
				normalized = normalized.WithContext(context.WithValue(normalized.Context(), callerCtx{}, original))
			}
		}
		if decoded.Protocol != sdk.Models {
			normalized.Header.Set("Content-Type", "application/json")
			normalized.Header.Set("Accept", "text/event-stream")
			if decoded.Protocol == sdk.Tool {
				normalized.Header.Set("Accept", "application/json")
			}
		} else {
			normalized.Body = nil
			normalized.Header.Set("Accept", "application/json")
		}
		normalized = aliasRequest(normalized, access.Caller(normalized.Context()))
		next.ServeHTTP(reply, normalized)
	})
}

func validProtocolModel(model string) bool {
	checked, err := validateModel(model)
	if err != nil || checked != model || strings.ContainsAny(model, "?#%\\\r\n") {
		return false
	}
	for _, segment := range strings.Split(model, "/") {
		if segment == "" || segment == "." || segment == ".." {
			return false
		}
	}
	return true
}
