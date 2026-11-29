package graph

import (
	"context"
	"encoding/json"
	"fmt"
	"net/url"
	"strings"

	"windshift/internal/teams"
)

// TeamsSource reads and writes one Microsoft Teams channel through Graph.
//
// A channel is not a mailbox: there are no folders and no UID space. Messages
// are addressed by team id plus channel id, resumed from a delta link, and
// changed only by posting a reply.
type TeamsSource struct {
	client    *Client
	teamID    string
	channelID string
}

// NewTeamsSource binds a client to one team+channel pair.
func NewTeamsSource(client *Client, teamID, channelID string) (*TeamsSource, error) {
	teamID = strings.TrimSpace(teamID)
	channelID = strings.TrimSpace(channelID)
	if teamID == "" {
		return nil, fmt.Errorf("graph teams: team id is required")
	}
	if channelID == "" {
		return nil, fmt.Errorf("graph teams: channel id is required")
	}
	if client == nil {
		return nil, fmt.Errorf("graph teams: client is required")
	}
	return &TeamsSource{client: client, teamID: teamID, channelID: channelID}, nil
}

// channelPath is the Graph path for this channel's messages.
func (t *TeamsSource) channelPath() string {
	return "/teams/" + url.PathEscape(t.teamID) + "/channels/" + url.PathEscape(t.channelID)
}

// graphTeamsMessage is one chatMessage as Graph returns it.
type graphTeamsMessage struct {
	ID              string `json:"id"`
	ReplyToID       string `json:"replyToId"`
	CreatedDateTime string `json:"createdDateTime"`
	DeletedDateTime string `json:"deletedDateTime"`
	MessageType     string `json:"messageType"`
	WebURL          string `json:"webUrl"`
	From            *struct {
		User *struct {
			DisplayName string `json:"displayName"`
			ID          string `json:"id"`
		} `json:"user"`
		Application *struct {
			DisplayName string `json:"displayName"`
			ID          string `json:"id"`
		} `json:"application"`
	} `json:"from"`
	Body struct {
		ContentType string `json:"contentType"`
		Content     string `json:"content"`
	} `json:"body"`
}

type graphTeamsList struct {
	Value    []graphTeamsMessage `json:"value"`
	NextLink string              `json:"@odata.nextLink"`
	Delta    string              `json:"@odata.deltaLink"`
}

// Open performs one Graph call so a misconfigured team or channel fails at
// configuration time instead of silently delivering nothing.
func (t *TeamsSource) Open(ctx context.Context, ref teams.ChannelRef) error {
	if ref.TeamID != "" && ref.TeamID != t.teamID {
		return fmt.Errorf("graph teams: source is bound to team %s, refusing %s", t.teamID, ref.TeamID)
	}
	if ref.ChannelID != "" && ref.ChannelID != t.channelID {
		return fmt.Errorf("graph teams: source is bound to channel %s, refusing %s", t.channelID, ref.ChannelID)
	}
	_, err := t.client.Get(ctx, t.channelPath(), "application/json")
	return err
}

// Fetch returns one page of messages newer than checkpoint, oldest first.
//
// An empty checkpoint starts a fresh delta round. Graph returns the newest
// messages first in the initial listing, so the page is reversed to honour the
// oldest-first contract consumers rely on for ordering comments.
func (t *TeamsSource) Fetch(ctx context.Context, checkpoint string, batch int) (teams.Batch, error) {
	if batch <= 0 {
		batch = 50
	}
	endpoint := strings.TrimSpace(checkpoint)
	if endpoint == "" {
		endpoint = t.channelPath() + "/messages/delta?$top=" + fmt.Sprint(batch)
	}

	raw, err := t.client.Get(ctx, endpoint, "application/json")
	if err != nil {
		return teams.Batch{}, err
	}
	var page graphTeamsList
	if err := json.Unmarshal(raw, &page); err != nil {
		return teams.Batch{}, fmt.Errorf("graph teams: decode messages: %w", err)
	}

	messages := make([]teams.Message, 0, len(page.Value))
	for _, m := range page.Value {
		// Tombstones and system events carry no author content. Ingesting them
		// would create empty tickets for deletions and membership changes.
		if m.DeletedDateTime != "" || !teams.IngestableType(m.MessageType) {
			continue
		}
		messages = append(messages, teams.Message{
			Ref:       m.ID,
			BodyHTML:  m.Body.Content,
			Author:    teamsAuthor(m),
			CreatedAt: m.CreatedDateTime,
			ReplyToID: m.ReplyToID,
		})
	}
	reverseMessages(messages)

	next := page.Delta
	if next == "" {
		next = page.NextLink
	}
	if next == "" {
		// No cursor means this page was the whole listing: re-reading the same
		// checkpoint would replay it. Resume after the newest message instead.
		next = checkpoint
	}
	return teams.Batch{Messages: messages, Checkpoint: next}, nil
}

func teamsAuthor(m graphTeamsMessage) string {
	if m.From == nil {
		return ""
	}
	if m.From.User != nil && m.From.User.DisplayName != "" {
		return m.From.User.DisplayName
	}
	if m.From.Application != nil {
		return m.From.Application.DisplayName
	}
	return ""
}

func reverseMessages(m []teams.Message) {
	for i, j := 0, len(m)-1; i < j; i, j = i+1, j-1 {
		m[i], m[j] = m[j], m[i]
	}
}

// Post replies into the channel. replyToID empty starts a new root post.
func (t *TeamsSource) Post(ctx context.Context, replyToID, bodyHTML string) (teams.Message, error) {
	body := map[string]any{
		"body": map[string]string{"contentType": "html", "content": bodyHTML},
	}

	path := t.channelPath() + "/messages"
	if replyToID != "" {
		path += "/" + url.PathEscape(replyToID) + "/replies"
	}

	tok, err := t.client.AccessToken(ctx)
	if err != nil {
		return teams.Message{}, err
	}
	raw, err := t.client.PostJSON(ctx, path, tok, body)
	if err != nil {
		return teams.Message{}, err
	}

	var posted graphTeamsMessage
	if len(raw) > 0 {
		if err := json.Unmarshal(raw, &posted); err != nil {
			return teams.Message{}, fmt.Errorf("graph teams: decode posted message: %w", err)
		}
	}
	return teams.Message{
		Ref:       posted.ID,
		BodyHTML:  bodyHTML,
		Author:    teamsAuthor(posted),
		CreatedAt: posted.CreatedDateTime,
		ReplyToID: replyToID,
	}, nil
}

// Close releases nothing: the client is shared across workloads and owns its
// own connection pool. It exists to satisfy the Source contract.
func (t *TeamsSource) Close() error { return nil }

var _ teams.Source = (*TeamsSource)(nil)
