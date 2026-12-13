package services

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"log/slog"
	"strings"
	"time"

	"windshift/internal/database"
	"windshift/internal/itemevents"
	"windshift/internal/models"
	"windshift/internal/repository"
	"windshift/internal/sanitize"
	"windshift/internal/teams"
)

// WindshiftTag marks posts this integration authored. The Teams webhook drops
// any message carrying it, so a post we mirrored into Teams cannot come back
// through the webhook as a second, duplicate comment.
const WindshiftTag = "[Windshift]"

// TeamsSyncService mirrors Microsoft Teams channel conversations into Windshift
// tickets and mirrored ticket comments back into the originating Teams thread.
//
// Teams -> Windshift arrives by webhook (ProcessMessage); Windshift -> Teams is
// pushed on comment create (PostComment). Only one of the two directions can
// create a ticket, so the thread mapping is the sole source of identity and the
// loop guard is the WindshiftTag prefix plus the webhook's own id dedup.
type TeamsSyncService struct {
	db       database.Database
	repo     *repository.TeamsSyncRepository
	provider teams.Provider
	comments *CommentService
	items    *repository.ItemRepository
}

// NewTeamsSyncService constructs the service with production wiring. provider
// may be nil, in which case outbound posts fail loudly instead of silently
// dropping a comment.
func NewTeamsSyncService(db database.Database, provider teams.Provider) *TeamsSyncService {
	return &TeamsSyncService{
		db:       db,
		repo:     repository.NewTeamsSyncRepository(db),
		provider: provider,
		comments: NewCommentService(db),
		items:    repository.NewItemRepository(db),
	}
}

// teamsChannelConfig is the slice of a teams channel row this service needs.
type teamsChannelConfig struct {
	ChannelRowID int
	WorkspaceID  int
	Status       string
	Direction    string
	TeamID       string
	GraphChannel string
	// TenantID is the directory the channel's app registration belongs to.
	// It keys thread mappings; it is never taken from a message sender.
	TenantID string
	Config   models.ChannelConfig
}

// loadChannel resolves a Windshift channel row plus its parsed config.
func (s *TeamsSyncService) loadChannel(ctx context.Context, channelRowID int) (*teamsChannelConfig, error) {
	var configJSON, status, direction string
	err := s.db.QueryRow(`
		SELECT id, status, direction, COALESCE(config, '{}')
		FROM channels
		WHERE id = ? AND type = 'teams'`, channelRowID).
		Scan(&channelRowID, &status, &direction, &configJSON)
	if err != nil {
		if err == sql.ErrNoRows {
			return nil, fmt.Errorf("channel %d is not a teams channel", channelRowID)
		}
		return nil, fmt.Errorf("load teams channel %d: %w", channelRowID, err)
	}
	var cfg models.ChannelConfig
	if err := json.Unmarshal([]byte(configJSON), &cfg); err != nil {
		return nil, fmt.Errorf("parse teams channel %d config: %w", channelRowID, err)
	}
	return &teamsChannelConfig{
		ChannelRowID: channelRowID,
		WorkspaceID:  cfg.TeamsWorkspaceID,
		Status:       status,
		Direction:    direction,
		TeamID:       cfg.TeamsTeamID,
		GraphChannel: cfg.TeamsChannelID,
		TenantID:     cfg.GraphTenantID,
		Config:       cfg,
	}, nil
}

// ProcessMessage ingests one message pushed by the Teams webhook.
//
// Root posts open a ticket; replies append a comment to the ticket their root
// opened. A reply whose root is unknown (the ticket was never created, or the
// mapping was pruned) opens its own ticket rather than being dropped: losing a
// customer message silently is worse than a slightly odd ticket.
func (s *TeamsSyncService) ProcessMessage(ctx context.Context, channelRowID int, msg teams.Message) error {
	if msg.Ref == "" {
		return fmt.Errorf("teams message has no id")
	}
	if teams.IsOwnTag(msg.BodyHTML) {
		return nil
	}
	ch, err := s.loadChannel(ctx, channelRowID)
	if err != nil {
		return err
	}
	if ch.WorkspaceID == 0 {
		return fmt.Errorf("teams channel %d has no target workspace", channelRowID)
	}
	thread := ch.thread(msg)

	if _, exists, err := s.repo.GetTicketID(thread); err != nil {
		return err
	} else if exists {
		return nil
	}

	var ticketID int
	var isRoot bool

	if msg.ReplyToID == "" {
		ticketID, err = s.createTicket(ctx, ch, msg)
		if err != nil {
			return fmt.Errorf("create ticket for teams root post %s: %w", msg.Ref, err)
		}
		isRoot = true
	} else {
		parentID, exists, err := s.repo.GetTicketID(ch.threadFor(msg.ReplyToID, msg.ReplyToID))
		if err != nil {
			return err
		}
		if exists {
			if err := s.addComment(ctx, parentID, msg); err != nil {
				return fmt.Errorf("append teams reply %s to ticket %d: %w", msg.Ref, parentID, err)
			}
			ticketID, isRoot = parentID, false
		} else {
			slog.Warn("teams reply has no known root; opening a ticket for it",
				slog.String("component", "teams_sync"),
				slog.String("message_id", msg.Ref),
				slog.String("reply_to", msg.ReplyToID))
			ticketID, err = s.createTicket(ctx, ch, msg)
			if err != nil {
				return fmt.Errorf("create ticket for orphaned teams reply %s: %w", msg.Ref, err)
			}
			isRoot = true
		}
	}

	return s.repo.MapMessageToTicket(thread, ch.ChannelRowID, ticketID, isRoot)
}

// thread coordinates one message for the mapping key. A root message is its
// own thread root; a reply belongs to the thread its ReplyToID names.
func (c *teamsChannelConfig) thread(msg teams.Message) repository.TeamsThread {
	root := msg.ReplyToID
	if root == "" {
		root = msg.Ref
	}
	return c.threadFor(root, msg.Ref)
}

// threadFor builds the key for one message id inside an existing thread root.
func (c *teamsChannelConfig) threadFor(root, messageID string) repository.TeamsThread {
	return repository.TeamsThread{
		TenantID:       c.TenantID,
		GroupID:        c.TeamID,
		ChannelGraphID: c.GraphChannel,
		RootMessageID:  root,
		MessageID:      messageID,
	}
}

// createTicket opens a ticket through the shared creation service so Teams
// tickets get the same status resolution, item-type validation, workspace
// numbering, and events as every other inbound channel.
func (s *TeamsSyncService) createTicket(ctx context.Context, ch *teamsChannelConfig, msg teams.Message) (int, error) {
	title, description := teamsTitleAndBody(msg)
	params := ItemCreationParams{
		WorkspaceID:   ch.WorkspaceID,
		Title:         title,
		Description:   description,
		StatusID:      resolveTeamRootStatus(ch.Config),
		ChannelID:     &ch.ChannelRowID,
		EventMetadata: itemevents.Integration(msg.Ref, "teams"),
	}
	if msg.CreatedAt != "" {
		if created, err := time.Parse(time.RFC3339, msg.CreatedAt); err == nil {
			params.CreatedAt = &created
		}
	}
	id, err := CreateItemContext(ctx, s.db, params)
	if err != nil {
		return 0, err
	}
	return int(id), nil
}

// resolveTeamRootStatus honours an explicitly configured initial status. When
// unset the shared creation path resolves the workspace's default, which is
// what a ticket that arrives without a status should get.
func resolveTeamRootStatus(cfg models.ChannelConfig) *int {
	if cfg.TeamsInitialStatusID <= 0 {
		return nil
	}
	statusID := cfg.TeamsInitialStatusID
	return &statusID
}

// addComment appends a Teams reply as an imported comment, preserving the
// original author display name and timestamp. Imported comments are historical:
// they carry no notifications, webhooks, or outbound email of their own.
func (s *TeamsSyncService) addComment(ctx context.Context, ticketID int, msg teams.Message) error {
	created := time.Now()
	if msg.CreatedAt != "" {
		if parsed, err := time.Parse(time.RFC3339, msg.CreatedAt); err == nil {
			created = parsed
		}
	}
	content := teamsCommentContent(msg)
	_, err := s.comments.CreateImported(CreateCommentParams{
		ItemID:        ticketID,
		Content:       content,
		CreatedAt:     &created,
		EventMetadata: itemevents.Integration(msg.Ref, "teams"),
	})
	return err
}

// teamsTitleAndBody splits a Teams post into a ticket title and a description.
// Teams posts are HTML fragments, so the title is a sanitised single line and
// the description keeps the rich body.
func teamsTitleAndBody(msg teams.Message) (title, description string) {
	plain := sanitize.PlainTextField.Sanitize(stripHTMLTags(msg.BodyHTML))
	plain = strings.Join(strings.Fields(plain), " ")
	if plain == "" {
		plain = "Teams message"
	}
	if author := strings.TrimSpace(msg.Author); author != "" {
		plain = author + ": " + plain
	}
	if len([]rune(plain)) > 120 {
		plain = string([]rune(plain)[:120]) + "…"
	}
	return plain, sanitize.RichText.Sanitize(msg.BodyHTML)
}

// teamsCommentContent renders a Teams reply for storage, attributing the author
// because Teams authors are display names, not Windshift users.
func teamsCommentContent(msg teams.Message) string {
	body := sanitize.Comment.Sanitize(msg.BodyHTML)
	if author := strings.TrimSpace(msg.Author); author != "" {
		return "**" + author + "** (Microsoft Teams): " + body
	}
	return "Microsoft Teams: " + body
}

// stripHTMLTags removes markup for title derivation. It is deliberately crude:
// the description keeps the rich body, and the title only needs to be readable.
func stripHTMLTags(html string) string {
	var b strings.Builder
	inTag := false
	for _, r := range html {
		switch {
		case r == '<':
			inTag = true
		case r == '>':
			inTag = false
			b.WriteRune(' ')
		case !inTag:
			b.WriteRune(r)
		}
	}
	return b.String()
}

// PostComment mirrors a Windshift ticket comment into the Teams thread that
// opened the ticket. It is a no-op for tickets with no Teams origin, so callers
// can invoke it for every comment without checking first.
func (s *TeamsSyncService) PostComment(ctx context.Context, ticketID, authorID int, body string) error {
	rootMessageID, channelRowID, err := s.repo.RootMapping(ticketID)
	if err != nil {
		return err
	}
	if rootMessageID == "" {
		return nil // ticket did not come from Teams
	}
	if s.provider == nil {
		return fmt.Errorf("teams provider is not configured")
	}

	ch, err := s.loadChannel(ctx, channelRowID)
	if err != nil {
		return err
	}
	// Mirroring writes into Teams: only an enabled channel that sends may.
	if ch.Status != "enabled" || (ch.Direction != "outbound" && ch.Direction != "both") {
		return nil
	}
	source, err := s.provider.OpenChannel(ctx, &ch.Config, teams.ChannelRef{
		TeamID:    ch.TeamID,
		ChannelID: ch.GraphChannel,
	})
	if err != nil {
		return fmt.Errorf("open teams channel %d: %w", channelRowID, err)
	}
	defer func() { _ = source.Close() }()

	prefix := WindshiftTag
	if name := s.displayName(ctx, authorID); name != "" {
		prefix = WindshiftTag + " " + name + ":"
	}
	if _, err := source.Post(ctx, rootMessageID, "<p>"+prefix+" "+body+"</p>"); err != nil {
		return fmt.Errorf("post comment to teams thread %s: %w", rootMessageID, err)
	}
	return nil
}

// displayName resolves an author for attribution. A missing user is not an
// error: the post still goes out, just without a name.
func (s *TeamsSyncService) displayName(ctx context.Context, userID int) string {
	if userID <= 0 {
		return ""
	}
	var name string
	_ = s.db.QueryRow(`SELECT TRIM(first_name || ' ' || last_name) FROM users WHERE id = ?`, userID).Scan(&name)
	return sanitize.PlainTextField.Sanitize(name)
}
