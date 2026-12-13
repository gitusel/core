package repository

import (
	"database/sql"
	"errors"
	"fmt"

	"windshift/internal/database"
)

// TeamsThread identifies one Teams message by its full thread coordinates.
//
// Graph message ids are unique only within a chat/channel/reply-to-message, so
// a bare id can collide across threads in the same channel. Tenant and group
// come from the channel's Graph configuration, never from the message sender:
// a guest posts from another tenant, which must not split the thread.
type TeamsThread struct {
	TenantID       string
	GroupID        string
	ChannelGraphID string
	RootMessageID  string
	MessageID      string
}

// TeamsSyncRepository persists the mapping between Teams messages and the
// Windshift tickets they opened. It holds no polling state: Teams is ingested
// by webhook, so the only durable fact is which ticket a thread belongs to.
type TeamsSyncRepository struct {
	db database.Database
}

// NewTeamsSyncRepository constructs a new repository.
func NewTeamsSyncRepository(db database.Database) *TeamsSyncRepository {
	return &TeamsSyncRepository{db: db}
}

// GetTicketID looks up the ticket a Teams message opened or commented on.
func (r *TeamsSyncRepository) GetTicketID(thread TeamsThread) (int, bool, error) {
	var ticketID int
	err := r.db.QueryRow(`
		SELECT ticket_id FROM teams_ticket_mapping
		WHERE tenant_id = ? AND group_id = ? AND channel_graph_id = ?
		  AND root_message_id = ? AND message_id = ?`,
		thread.TenantID, thread.GroupID, thread.ChannelGraphID,
		thread.RootMessageID, thread.MessageID).Scan(&ticketID)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return 0, false, nil
		}
		return 0, false, fmt.Errorf("lookup teams message %s: %w", thread.MessageID, err)
	}
	return ticketID, true, nil
}

// RootMapping returns the root Teams message and channel row a ticket came
// from. An empty message id means the ticket has no Teams origin, which is the
// normal case for every ticket created in Windshift itself.
func (r *TeamsSyncRepository) RootMapping(ticketID int) (rootMessageID string, channelRowID int, err error) {
	err = r.db.QueryRow(`
		SELECT root_message_id, channel_id FROM teams_ticket_mapping
		WHERE ticket_id = ? AND is_root = true`, ticketID).Scan(&rootMessageID, &channelRowID)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return "", 0, nil
		}
		return "", 0, fmt.Errorf("lookup teams root for ticket %d: %w", ticketID, err)
	}
	return rootMessageID, channelRowID, nil
}

// MapMessageToTicket records which ticket a Teams message belongs to. It is
// idempotent: a webhook retry must not fail on an existing mapping.
func (r *TeamsSyncRepository) MapMessageToTicket(thread TeamsThread, channelRowID, ticketID int, isRoot bool) error {
	_, err := r.db.ExecWrite(`
		INSERT INTO teams_ticket_mapping
			(tenant_id, group_id, channel_graph_id, root_message_id, message_id, channel_id, ticket_id, is_root)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT (tenant_id, group_id, channel_graph_id, root_message_id, message_id) DO NOTHING`,
		thread.TenantID, thread.GroupID, thread.ChannelGraphID, thread.RootMessageID,
		thread.MessageID, channelRowID, ticketID, isRoot)
	if err != nil {
		return fmt.Errorf("map teams message %s to ticket %d: %w", thread.MessageID, ticketID, err)
	}
	return nil
}
