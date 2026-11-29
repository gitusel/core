package repository

import (
	"database/sql"
	"errors"
	"fmt"

	"windshift/internal/database"
)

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
func (r *TeamsSyncRepository) GetTicketID(teamsMessageID string) (int, bool, error) {
	var ticketID int
	err := r.db.QueryRow(`
		SELECT ticket_id FROM teams_ticket_mapping WHERE teams_message_id = ?`,
		teamsMessageID).Scan(&ticketID)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return 0, false, nil
		}
		return 0, false, fmt.Errorf("lookup teams message %s: %w", teamsMessageID, err)
	}
	return ticketID, true, nil
}

// RootMapping returns the root Teams message and channel row a ticket came
// from. An empty message id means the ticket has no Teams origin, which is the
// normal case for every ticket created in Windshift itself.
func (r *TeamsSyncRepository) RootMapping(ticketID int) (teamsMessageID string, channelRowID int, err error) {
	err = r.db.QueryRow(`
		SELECT teams_message_id, channel_id FROM teams_ticket_mapping
		WHERE ticket_id = ? AND is_root = true`, ticketID).Scan(&teamsMessageID, &channelRowID)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return "", 0, nil
		}
		return "", 0, fmt.Errorf("lookup teams root for ticket %d: %w", ticketID, err)
	}
	return teamsMessageID, channelRowID, nil
}

// MapMessageToTicket records which ticket a Teams message belongs to. It is
// idempotent: a webhook retry must not fail on an existing mapping.
func (r *TeamsSyncRepository) MapMessageToTicket(teamsMessageID string, channelRowID, ticketID int, isRoot bool) error {
	_, err := r.db.ExecWrite(`
		INSERT INTO teams_ticket_mapping (teams_message_id, channel_id, ticket_id, is_root)
		VALUES (?, ?, ?, ?)
		ON CONFLICT (teams_message_id) DO NOTHING`,
		teamsMessageID, channelRowID, ticketID, isRoot)
	if err != nil {
		return fmt.Errorf("map teams message %s to ticket %d: %w", teamsMessageID, ticketID, err)
	}
	return nil
}
