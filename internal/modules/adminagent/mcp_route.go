package adminagent

import (
	"bytes"
	"context"
	"net/http"
	"slices"
	"strings"
	"time"

	adminCoreModule "github.com/Team-Haruki/Haruki-Toolbox-Backend/internal/modules/admincore"
	harukiAPIHelper "github.com/Team-Haruki/Haruki-Toolbox-Backend/internal/platform/api"
	"github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/database/postgresql"

	"encoding/json/jsontext"

	"github.com/gofiber/fiber/v3"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

const (
	// MCPPath is where a support agent reaches the tools. It has an Oathkeeper
	// rule of its own, without a session.
	MCPPath = "/api/agent/mcp"
	// MCPRequestBodyLimit is what one request may bring.
	MCPRequestBodyLimit = 256 << 10
)

// There is no session, and the answer is one JSON document.
var mcpOptions = mcp.StreamableHTTPOptions{Stateless: true, JSONResponse: true, MaxRequestBodyBytes: MCPRequestBodyLimit}

// RegisterAgentRoutes registers the entrance of the support agent. Without
// somebody who may have tokens there is none.
func RegisterAgentRoutes(apiHelper *harukiAPIHelper.HarukiToolboxRouterHelpers, config Config, tickets TicketReader, replies TicketReplier) {
	if !config.Enabled() {
		return
	}
	registerMCP(apiHelper, newTokenService(apiHelper, config), newAgentServer(apiHelper, config, tickets, replies, newRequestService(apiHelper), apiHelper.SessionHandler, time.Now))
}

func registerMCP(apiHelper *harukiAPIHelper.HarukiToolboxRouterHelpers, tokens *tokenService, agent *agentServer) {
	apiHelper.Router.Post(MCPPath, refuseBrowsers, requireToken(apiHelper, tokens), handleMCP(agent.handler()))
}

func newAgentServer(apiHelper *harukiAPIHelper.HarukiToolboxRouterHelpers, config Config, tickets TicketReader, replies TicketReplier, requests *requestService, identities IdentityReader, now func() time.Time) *agentServer {
	return &agentServer{
		limiter:  &limiter{redis: apiHelper.DBManager.Redis},
		places:   newReadPlaces(),
		tokens:   &tokenService{db: apiHelper.DBManager.DB, config: config, now: now},
		tickets:  tickets,
		replies:  replies,
		accounts: &accountService{db: apiHelper.DBManager.DB, identities: identities, tickets: tickets, officialBotQQ: config.officialBotQQ, now: now},
		requests: requests,
		now:      now,
		audit: func(ctx context.Context, entry harukiAPIHelper.SystemLogEntry) {
			_ = harukiAPIHelper.WriteSystemLog(ctx, apiHelper, entry) // it logs its errors
		},
		refused: func(ctx context.Context, who *caller, reason string) {
			ip := ""
			if who.entry.IP != nil {
				ip = *who.entry.IP
			}
			countRefusal(ctx, apiHelper, who.token, ip, reason, now())
		},
		admitAudit: func(ctx context.Context, who *caller, reason string) bool {
			return adminCoreModule.AdmitDeniedAudit(ctx, apiHelper, auditTargetToken+":"+who.token.ID, reason)
		},
	}
}

// refuseBrowsers turns away what a page of some website sends. No page has any
// business here, and browsers name the page in every POST request.
func refuseBrowsers(c fiber.Ctx) error {
	if len(c.Request().Header.Peek(fiber.HeaderOrigin)) != 0 {
		return c.Status(fiber.StatusForbidden).JSON(fiber.Map{"error": "browsers_not_allowed"})
	}
	return c.Next()
}

// handleMCP passes the request on to the MCP library, which needs the types of
// net/http. What the tools get is a copy: Fiber reuses the request after the
// answer, and a tool that is called off may still be running then.
func handleMCP(mcpHandler http.Handler) fiber.Handler {
	return func(c fiber.Ctx) error {
		row, ok := c.Locals(callerLocal).(*postgresql.AdminAgentToken)
		if !ok {
			return fiber.ErrUnauthorized // unreachable: requireToken comes first
		}
		body := c.Request().Body() // as sent: nothing is unpacked here
		if len(body) > MCPRequestBodyLimit {
			return c.Status(fiber.StatusRequestEntityTooLarge).JSON(fiber.Map{"error": "request_too_large"})
		}
		// The library reads into nested values without an end; this stops early.
		if !jsontext.Value(body).IsValid() {
			return c.Status(fiber.StatusBadRequest).JSON(fiber.Map{"error": "invalid_json"})
		}
		ctx := context.WithValue(c.Context(), callerKey{}, newCaller(c, row))
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, MCPPath, bytes.NewReader(bytes.Clone(body)))
		if err != nil {
			return harukiAPIHelper.ErrorInternal(c, err, "failed to read the request")
		}
		for name, value := range c.Request().Header.All() {
			if name := http.CanonicalHeaderKey(string(name)); name == "Accept" || name == "Content-Type" || strings.HasPrefix(name, "Mcp-") {
				req.Header.Add(name, string(value))
			}
		}
		answer := &bufferedAnswer{header: http.Header{}, status: http.StatusOK}
		mcpHandler.ServeHTTP(answer, req)

		for name, values := range answer.header {
			for _, value := range values {
				c.Response().Header.Add(name, value)
			}
		}
		c.Set(fiber.HeaderCacheControl, "no-store")
		return c.Status(answer.status).Send(answer.body.Bytes())
	}
}

// bufferedAnswer keeps an answer until it is complete. The library writes no
// streams here.
type bufferedAnswer struct {
	header http.Header
	status int
	sent   bool
	body   bytes.Buffer
}

func (a *bufferedAnswer) Header() http.Header { return a.header }

func (a *bufferedAnswer) WriteHeader(status int) {
	if !a.sent {
		a.status, a.sent = status, true
	}
}

func (a *bufferedAnswer) Write(content []byte) (int, error) {
	a.sent = true
	return a.body.Write(content)
}

// caller is the token that a request shows, and what is needed of the request
// once Fiber has it back.
type caller struct {
	token *postgresql.AdminAgentToken
	role  string
	// entry is what the audit entries of this request have in common.
	entry harukiAPIHelper.SystemLogEntry
}

type callerKey struct{}

func callerOf(ctx context.Context) *caller {
	who, _ := ctx.Value(callerKey{}).(*caller)
	return who
}

func newCaller(c fiber.Ctx, token *postgresql.AdminAgentToken) *caller {
	role, _ := c.Locals("userRole").(string)
	targetType := auditTargetToken
	entry := harukiAPIHelper.BuildSystemLogEntryFromFiber(c, auditToolCall, harukiAPIHelper.SystemLogResultSuccess, &targetType, &token.ID, map[string]any{"viaAgent": viaAgent(token)})
	for _, field := range []**string{&entry.IP, &entry.UserAgent, &entry.Method, &entry.Path} {
		if *field != nil {
			copied := strings.Clone(**field)
			*field = &copied
		}
	}
	return &caller{token: token, role: role, entry: entry}
}

func (w *caller) has(scope Scope) bool {
	return slices.Contains(w.token.Scopes, string(scope))
}
