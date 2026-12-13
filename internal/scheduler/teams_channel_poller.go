package scheduler

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"sync"
	"time"

	"windshift/internal/database"
	"windshift/internal/models"
	"windshift/internal/secretutil"
	"windshift/internal/teams"
)

// TeamsIngestor is the pipeline a polled Teams message is handed to. The Teams
// sync service implements it; keeping the scheduler on an interface lets tests
// feed a fake without Graph or a database.
type TeamsIngestor interface {
	ProcessMessage(ctx context.Context, channelRowID int, msg teams.Message) error
}

// TeamsChannelPoller pulls Teams channel messages from Graph and feeds them to
// the Teams ingest pipeline. It is the polling alternative to the inbound
// webhook: it needs no public URL and no Graph change subscription, only the
// app's read access to the channel.
//
// The poll cursor is the email_intake_state.graph_delta_link for the channel's
// intake, the same per-intake column the Graph mailbox delta uses. An empty
// cursor starts a fresh round from the channel's current state.
type TeamsChannelPoller struct {
	db         database.Database
	provider   teams.Provider
	ingestor   TeamsIngestor
	encryption secretutil.Encryptor

	ticker       *time.Ticker
	stopChan     chan struct{}
	done         chan struct{}
	mu           sync.RWMutex
	running      bool
	pollInterval time.Duration
	batchSize    int
}

// NewTeamsChannelPoller creates a poller. provider may be nil, in which case a
// tick logs and skips instead of panicking.
func NewTeamsChannelPoller(db database.Database, provider teams.Provider, ingestor TeamsIngestor, encryption secretutil.Encryptor) *TeamsChannelPoller {
	return &TeamsChannelPoller{
		db:           db,
		provider:     provider,
		ingestor:     ingestor,
		encryption:   encryption,
		stopChan:     make(chan struct{}),
		pollInterval: 2 * time.Minute,
		batchSize:    50,
	}
}

// SetPollInterval overrides the poll cadence. Non-positive values keep the
// current setting.
func (t *TeamsChannelPoller) SetPollInterval(interval time.Duration) {
	if interval <= 0 {
		return
	}
	t.mu.Lock()
	t.pollInterval = interval
	t.mu.Unlock()
}

// Start begins polling in the background. One tick runs immediately so a
// restart does not wait a full interval for new posts.
func (t *TeamsChannelPoller) Start() {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.running {
		return
	}
	t.ticker = time.NewTicker(t.pollInterval)
	t.stopChan = make(chan struct{})
	t.done = make(chan struct{})
	t.running = true
	go t.loop()
}

// Stop halts polling and waits for the loop to exit.
func (t *TeamsChannelPoller) Stop() {
	t.mu.Lock()
	if !t.running {
		t.mu.Unlock()
		return
	}
	t.running = false
	t.ticker.Stop()
	close(t.stopChan)
	done := t.done
	t.mu.Unlock()
	<-done
}

func (t *TeamsChannelPoller) loop() {
	defer close(t.done)
	t.poll()
	for {
		select {
		case <-t.stopChan:
			return
		case <-t.ticker.C:
			t.poll()
		}
	}
}

// poll processes every enabled inbound Teams channel once.
func (t *TeamsChannelPoller) poll() {
	if t.provider == nil || t.ingestor == nil {
		return
	}
	ctx := context.Background()
	rows, err := t.db.QueryContext(ctx, `
		SELECT id FROM channels
		WHERE type = 'teams' AND direction IN ('inbound', 'both') AND status = 'enabled'
		ORDER BY id`)
	if err != nil {
		slog.Error("teams poller: list channels", "error", err)
		return
	}
	var ids []int
	for rows.Next() {
		var id int
		if err := rows.Scan(&id); err == nil {
			ids = append(ids, id)
		}
	}
	_ = rows.Close()

	for _, id := range ids {
		channelCtx, cancel := context.WithTimeout(ctx, 2*time.Minute)
		if err := t.pollChannel(channelCtx, id); err != nil {
			slog.Error("teams poller: channel failed", "channel_id", id, "error", err)
		}
		cancel()
	}
}

// pollChannel fetches one page for one channel and advances its cursor only
// after every message in the page was ingested. A failed message leaves the
// cursor unchanged, so the next tick replays the page; ingest is idempotent.
func (t *TeamsChannelPoller) pollChannel(ctx context.Context, channelRowID int) error {
	var raw string
	if err := t.db.QueryRowContext(ctx, `SELECT COALESCE(config, '{}') FROM channels WHERE id = ?`, channelRowID).Scan(&raw); err != nil {
		return fmt.Errorf("load channel: %w", err)
	}
	var cfg models.ChannelConfig
	if err := json.Unmarshal([]byte(raw), &cfg); err != nil {
		return fmt.Errorf("parse channel config: %w", err)
	}
	// Channel secrets are stored encrypted; the provider expects plaintext.
	secret, err := secretutil.DecryptOrLegacy(t.encryption, cfg.GraphClientSecret)
	if err != nil {
		return fmt.Errorf("decrypt graph client secret: %w", err)
	}
	cfg.GraphClientSecret = secret
	teamID := strings.TrimSpace(cfg.TeamsTeamID)
	channelID := strings.TrimSpace(cfg.TeamsChannelID)
	if teamID == "" || channelID == "" {
		return fmt.Errorf("channel has no Teams team id or channel id")
	}
	source, err := t.provider.OpenChannel(ctx, &cfg, teams.ChannelRef{TeamID: teamID, ChannelID: channelID})
	if err != nil {
		return fmt.Errorf("open channel: %w", err)
	}
	defer func() { _ = source.Close() }()

	checkpoint, err := t.cursor(ctx, channelRowID)
	if err != nil {
		return err
	}
	t.mu.RLock()
	batch := t.batchSize
	t.mu.RUnlock()
	page, err := source.Fetch(ctx, checkpoint, batch)
	if err != nil {
		return fmt.Errorf("fetch: %w", err)
	}
	for _, msg := range page.Messages {
		// A reply is ingested only under its thread root's page: the root is
		// fetched separately, and ProcessMessage resolves the thread itself.
		if err := t.ingestor.ProcessMessage(ctx, channelRowID, msg); err != nil {
			return fmt.Errorf("ingest %s: %w", msg.Ref, err)
		}
	}
	if page.Checkpoint != "" && page.Checkpoint != checkpoint {
		if _, err := t.db.ExecWrite(`
			INSERT INTO teams_channel_state (channel_id, checkpoint, updated_at) VALUES (?, ?, CURRENT_TIMESTAMP)
			ON CONFLICT (channel_id) DO UPDATE SET checkpoint = excluded.checkpoint, updated_at = CURRENT_TIMESTAMP`,
			channelRowID, page.Checkpoint); err != nil {
			return fmt.Errorf("save cursor: %w", err)
		}
	}
	return nil
}

// cursor returns the channel's stored checkpoint. A channel with no state
// row has never polled, so its first tick starts a fresh round.
func (t *TeamsChannelPoller) cursor(ctx context.Context, channelRowID int) (string, error) {
	var link string
	err := t.db.QueryRowContext(ctx, `SELECT COALESCE(checkpoint, '') FROM teams_channel_state WHERE channel_id = ?`, channelRowID).Scan(&link)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return "", nil
		}
		return "", fmt.Errorf("load cursor: %w", err)
	}
	return link, nil
}
