package handlers

import (
	"context"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"time"

	"windshift/internal/database"
	"windshift/internal/email"
	"windshift/internal/logger"
	"windshift/internal/models"
	"windshift/internal/repository"
	"windshift/internal/services"
	"windshift/internal/teams"
	"windshift/internal/webhook"
)

// WebhookHandler handles HTTP requests for webhook operations
type WebhookHandler struct {
	db                database.Database
	channelRepo       *repository.ChannelRepository
	itemRepo          *repository.ItemRepository
	webhookSender     *webhook.WebhookSender
	permissionService *services.PermissionService
	channelService    *services.ChannelService
	auditor           *logger.Auditor
	teamsSyncService  *services.TeamsSyncService
	encryption        email.Encryptor
}

// NewWebhookHandler creates a new webhook handler
func NewWebhookHandler(
	db database.Database,
	channelRepo *repository.ChannelRepository,
	itemRepo *repository.ItemRepository,
	webhookSender *webhook.WebhookSender,
	permissionService *services.PermissionService,
	channelService *services.ChannelService,
	auditor *logger.Auditor,
) *WebhookHandler {
	return &WebhookHandler{
		db:                db,
		channelRepo:       channelRepo,
		itemRepo:          itemRepo,
		webhookSender:     webhookSender,
		permissionService: permissionService,
		channelService:    channelService,
		auditor:           auditor,
	}
}

// SetTeamsSync attaches the Teams ingestion service. It is set separately
// because it needs the Graph provider, which the server builds after the
// channel handler chain.
func (h *WebhookHandler) SetTeamsSync(service *services.TeamsSyncService) {
	h.teamsSyncService = service
}

// SetEncryption supplies the at-rest cipher for channel secrets. The Teams
// webhook secret is stored encrypted like every other channel credential.
func (h *WebhookHandler) SetEncryption(enc email.Encryptor) {
	h.encryption = enc
}

// TriggerWebhook manually triggers a webhook for a specific item
// POST /api/webhooks/{webhookId}/trigger
// Body: { "item_id": 123 }
func (h *WebhookHandler) TriggerWebhook(w http.ResponseWriter, r *http.Request) {
	// Get current user for permission check
	user, ok := RequireAuth(w, r)
	if !ok {
		return
	}

	webhookID, ok := requireIDParam(w, r, "webhookId")
	if !ok {
		return
	}

	var request struct {
		ItemID int `json:"item_id"`
	}
	if !decodeChannelRequest(w, r, &request, false) {
		return
	}

	if request.ItemID == 0 {
		respondValidationError(w, r, "item_id is required")
		return
	}

	ctx, cancel := context.WithTimeout(r.Context(), 30*time.Second)
	defer cancel()

	// Verify webhook exists and is active
	channel, err := h.channelRepo.FindByID(ctx, webhookID)
	if errors.Is(err, repository.ErrNotFound) {
		respondNotFound(w, r, "webhook")
		return
	}
	if err != nil {
		respondNotFound(w, r, "webhook")
		return
	}

	if channel.Type != "webhook" {
		respondBadRequest(w, r, "Channel is not a webhook")
		return
	}

	// Get item workspace for permission check
	itemWorkspaceID, err := h.itemRepo.GetWorkspaceIDCtx(ctx, request.ItemID)
	if err != nil {
		respondNotFound(w, r, "item")
		return
	}

	// Check user has permission to the item's workspace
	hasPermission, err := h.permissionService.HasWorkspacePermission(user.ID, itemWorkspaceID, models.PermissionItemView)
	if err != nil || !hasPermission {
		respondNotFound(w, r, "item")
		return
	}

	// Triggering an outbound webhook ships an item payload to a configured
	// third-party URL. Item-view alone is not a sufficient capability to
	// initiate that — gate on channel management. See bughunt2.md Run 6
	// finding #3.
	canManage, err := h.channelService.UserCanManage(ctx, user.ID, webhookID)
	if err != nil {
		respondInternalError(w, r, err)
		return
	}
	if !canManage {
		respondNotFound(w, r, "webhook")
		return
	}

	// Trigger the webhook
	if err := h.webhookSender.TriggerManually(ctx, webhookID, request.ItemID); err != nil {
		respondBadRequest(w, r, err.Error())
		return
	}

	h.auditor.LogWithDetails(r, user, logger.ActionWebhookTrigger, logger.ResourceWebhook, &webhookID, "", map[string]any{"item_id": request.ItemID})

	respondJSONOK(w, map[string]any{
		"success": true,
		"message": "Webhook triggered successfully",
	})
}

// GetWebhooksForItem returns all webhooks that can be triggered for a specific item
// GET /api/items/{id}/webhooks
func (h *WebhookHandler) GetWebhooksForItem(w http.ResponseWriter, r *http.Request) {
	// Get current user for permission check
	user, ok := RequireAuth(w, r)
	if !ok {
		return
	}

	itemID, ok := requireIDParam(w, r, "id")
	if !ok {
		return
	}

	ctx, cancel := context.WithTimeout(r.Context(), 10*time.Second)
	defer cancel()

	// Get item workspace for permission check
	itemWorkspaceID, err := h.itemRepo.GetWorkspaceIDCtx(ctx, itemID)
	if err != nil {
		respondNotFound(w, r, "item")
		return
	}

	// Check user has permission to the item's workspace
	hasPermission, err := h.permissionService.HasWorkspacePermission(user.ID, itemWorkspaceID, models.PermissionItemView)
	if err != nil || !hasPermission {
		respondNotFound(w, r, "item")
		return
	}

	// Get all enabled outbound webhook channels
	channels, err := h.channelRepo.ListEnabledByTypeAndDirection(ctx, "webhook", "outbound")
	if err != nil {
		respondInternalError(w, r, err)
		return
	}

	type WebhookInfo struct {
		ID          int    `json:"id"`
		Name        string `json:"name"`
		ScopeType   string `json:"scope_type"`
		AutoTrigger bool   `json:"auto_trigger"`
		CanTrigger  bool   `json:"can_trigger"`
	}

	webhooks := make([]WebhookInfo, 0, len(channels))
	for _, c := range channels {
		canManage, manageErr := h.channelService.UserCanManage(ctx, user.ID, c.ID)
		if manageErr != nil {
			respondInternalError(w, r, manageErr)
			return
		}
		if !canManage {
			continue
		}
		var config models.ChannelConfig
		if err := json.Unmarshal([]byte(c.Config), &config); err != nil {
			continue
		}

		// Check if webhook can be triggered for this item (scope matching).
		// Collection scope returns false here for the same reason
		// WebhookSender.matchesScope returns false: the QL evaluator isn't
		// wired yet, and "trust the UI to filter on the right items" was
		// the prior heuristic — which let any item be claimed as
		// triggerable.
		canTrigger := false
		switch config.WebhookScopeType {
		case "all", "":
			canTrigger = true
		case "workspaces":
			for _, wsID := range config.WebhookWorkspaceIDs {
				if wsID == itemWorkspaceID {
					canTrigger = true
					break
				}
			}
		case "collections":
			canTrigger = false
		}

		webhooks = append(webhooks, WebhookInfo{
			ID:          c.ID,
			Name:        c.Name,
			ScopeType:   config.WebhookScopeType,
			AutoTrigger: config.WebhookAutoTrigger,
			CanTrigger:  canTrigger,
		})
	}

	respondJSONOK(w, webhooks)
}

// teamsWebhookPayload is the normalised body a Teams relay posts. Graph does
// not push chatMessage events to an arbitrary HTTPS endpoint without a bot
// registration, so a small relay (Power Automate, a Logic App, or the Teams
// workflow connector) posts the message shape here. Accepting the relay's shape
// keeps the server free of bot-framework plumbing while preserving the fields
// the sync needs.
type teamsWebhookPayload struct {
	// ChannelID is the Windshift channel row id (not a Graph id). The path
	// segment selects the channel; the body may omit it.
	ChannelID int `json:"channel_id,omitempty"`
	Messages  []struct {
		ID        string `json:"id"`
		Body      string `json:"body"`
		Author    string `json:"author"`
		ReplyToID string `json:"replyToId"`
		CreatedAt string `json:"createdAt"`
	} `json:"messages"`
}

// HandleTeamsWebhook receives pushed Microsoft Teams messages for one channel.
//
// POST /api/teams/webhook/{channelId}
//
// The channel row supplies the team/channel ids, the target workspace, and the
// shared secret. Authentication is a constant-time secret comparison: an
// unauthenticated endpoint that creates tickets is an open door.
func (h *WebhookHandler) HandleTeamsWebhook(w http.ResponseWriter, r *http.Request) {
	if h.teamsSyncService == nil {
		http.Error(w, "teams sync is not configured", http.StatusServiceUnavailable)
		return
	}
	channelID, ok := requireIDParam(w, r, "channelId")
	if !ok {
		return
	}

	cfg, err := h.teamsChannelConfig(r.Context(), channelID)
	if err != nil {
		http.Error(w, "unknown teams channel", http.StatusNotFound)
		return
	}
	if !h.authorizeTeamsWebhook(r, cfg.WebhookSecret) {
		http.Error(w, "invalid teams webhook secret", http.StatusUnauthorized)
		return
	}

	var payload teamsWebhookPayload
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<20)).Decode(&payload); err != nil {
		http.Error(w, "invalid teams payload", http.StatusBadRequest)
		return
	}

	processed := 0
	var firstErr error
	for _, incoming := range payload.Messages {
		msg := teams.Message{
			Ref:       incoming.ID,
			BodyHTML:  incoming.Body,
			Author:    incoming.Author,
			CreatedAt: incoming.CreatedAt,
			ReplyToID: incoming.ReplyToID,
		}
		if err := h.teamsSyncService.ProcessMessage(r.Context(), channelID, msg); err != nil {
			slog.Error("teams webhook: message rejected",
				slog.String("component", "teams_webhook"),
				slog.Int("channel_id", channelID),
				slog.String("message_id", incoming.ID),
				slog.Any("error", err))
			if firstErr == nil {
				firstErr = err
			}
			continue
		}
		processed++
	}

	// A partial failure is reported so the relay retries: mapping is idempotent,
	// so a retry replays only the messages that did not land.
	if firstErr != nil {
		http.Error(w, "one or more teams messages failed", http.StatusBadGateway)
		return
	}
	respondJSONOK(w, map[string]any{"status": "ok", "processed": processed})
}

// teamsChannelConfig is the slice of a teams channel row the webhook needs.
type teamsChannelConfig struct {
	WorkspaceID   int
	WebhookSecret string
}

// teamsChannelConfig loads the channel row and decrypts its webhook secret.
func (h *WebhookHandler) teamsChannelConfig(ctx context.Context, channelID int) (*teamsChannelConfig, error) {
	var rawConfig string
	err := h.db.QueryRow(`
		SELECT COALESCE(config, '{}') FROM channels
		WHERE id = ? AND type = 'teams' AND direction = 'inbound'`, channelID).Scan(&rawConfig)
	if err != nil {
		return nil, err
	}
	var cfg models.ChannelConfig
	if err := json.Unmarshal([]byte(rawConfig), &cfg); err != nil {
		return nil, fmt.Errorf("parse teams channel %d config: %w", channelID, err)
	}
	secret, err := email.DecryptOrLegacy(h.encryption, cfg.TeamsWebhookSecret)
	if err != nil {
		return nil, fmt.Errorf("decrypt teams webhook secret for channel %d: %w", channelID, err)
	}
	return &teamsChannelConfig{WorkspaceID: cfg.TeamsWorkspaceID, WebhookSecret: secret}, nil
}

// authorizeTeamsWebhook compares the presented secret in constant time. A
// channel with no stored secret accepts nothing: an empty secret must not mean
// "anyone may create tickets".
func (h *WebhookHandler) authorizeTeamsWebhook(r *http.Request, want string) bool {
	if want == "" {
		return false
	}
	got := r.Header.Get("X-Windshift-Teams-Secret")
	if got == "" {
		if user, pass, ok := r.BasicAuth(); ok && user == "teams" {
			got = pass
		}
	}
	return subtle.ConstantTimeCompare([]byte(got), []byte(want)) == 1
}
