package graph

import (
	"context"
	"encoding/json"
	"fmt"
	"net/url"
	"sort"
	"strings"
	"time"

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
	ID                   string `json:"id"`
	ReplyToID            string `json:"replyToId"`
	CreatedDateTime      string `json:"createdDateTime"`
	LastModifiedDateTime string `json:"lastModifiedDateTime"`
	DeletedDateTime      string `json:"deletedDateTime"`
	MessageType          string `json:"messageType"`
	WebURL               string `json:"webUrl"`
	From                 *struct {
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
}

// Open performs one Graph call so a misconfigured team or channel fails at
// configuration time instead of silently delivering nothing.
//
// It reads the messages listing rather than the channel metadata: the listing
// is what Fetch needs, and reading a team or channel object needs extra
// directory permissions (Team.ReadBasic.All) that a message-only app should
// not hold. The call's error is propagated, not ignored.
func (t *TeamsSource) Open(ctx context.Context, ref teams.ChannelRef) error {
	if ref.TeamID != "" && ref.TeamID != t.teamID {
		return fmt.Errorf("graph teams: source is bound to team %s, refusing %s", t.teamID, ref.TeamID)
	}
	if ref.ChannelID != "" && ref.ChannelID != t.channelID {
		return fmt.Errorf("graph teams: source is bound to channel %s, refusing %s", t.channelID, ref.ChannelID)
	}
	_, err := t.client.Get(ctx, t.channelPath()+"/messages?$top=1", "application/json")
	return err
}

// Fetch returns channel messages newer than checkpoint, oldest first.
//
// Graph has no documented per-channel delta: chatMessage delta is for a
// user's chats. The documented read is the paged /messages listing, so the
// checkpoint is the createdDateTime of the newest message already ingested.
// Each listed root is also expanded through /messages/{id}/replies, because a
// new reply does not change its root's position in the listing: Graph orders
// roots by whole-thread activity, so an old root can still carry new replies.
//
// Only items from the first page are returned per call. Advancing one page per
// call keeps each tick bounded and lets the poller persist progress.
func (t *TeamsSource) Fetch(ctx context.Context, checkpoint string, batch int) (teams.Batch, error) {
	if batch <= 0 {
		batch = 50
	}
	var since time.Time
	if checkpoint != "" {
		// RFC3339Nano keeps Graph's fractional seconds: truncating them would
		// let a message inside the cutoff's second pass After(since) next tick.
		parsed, err := time.Parse(time.RFC3339Nano, checkpoint)
		if err != nil {
			return teams.Batch{}, fmt.Errorf("graph teams: checkpoint %q is not an RFC 3339 time: %w", checkpoint, err)
		}
		// Comparisons are strict After, so a message exactly at the cutoff is
		// already excluded; shifting the cutoff would drop cutoff+1ns.
		since = parsed
	}

	firstRun := checkpoint == ""
	endpoint := t.channelPath() + "/messages?$top=" + fmt.Sprint(batch)

	// threadActivity is each seen thread's effective time, replies included.
	// Graph sorts roots by activity but a root's lastModified can predate its
	// replies, so the root timestamp alone is not the thread's activity.
	threadActivity := map[string]time.Time{}
	var messages []teams.Message
	newest := since
	for endpoint != "" {
		raw, err := t.client.Get(ctx, endpoint, "application/json")
		if err != nil {
			return teams.Batch{}, err
		}
		var page graphTeamsList
		if err := json.Unmarshal(raw, &page); err != nil {
			return teams.Batch{}, fmt.Errorf("graph teams: decode messages: %w", err)
		}
		pageMax := time.Time{}
		for _, root := range page.Value {
			if root.DeletedDateTime != "" || !teams.IngestableType(root.MessageType) {
				continue
			}
			known, seen := threadActivity[root.ID]
			if !seen && !firstRun {
				// A previously polled thread has no new replies, so its
				// activity is what the checkpoint already covers.
				known = since
			}
			activity := messageActivity(root)
			if activity.Before(known) {
				activity = known
			}

			// The first run is cutoff-only: it reads existing replies to learn
			// the channel's activity but emits nothing, so history never
			// becomes tickets.
			replySince := since
			if firstRun {
				replySince = time.Time{}
			}
			replies, err := t.replies(ctx, root.ID, replySince)
			if err != nil {
				return teams.Batch{}, err
			}
			for _, r := range replies {
				if created, ok := teamsTime(r.CreatedAt); ok && created.After(activity) {
					activity = created
				}
			}
			if !firstRun {
				if created, ok := teamsTime(root.CreatedDateTime); ok && created.After(since) {
					messages = append(messages, teamsMessage(root, ""))
				}
				messages = append(messages, replies...)
			}
			threadActivity[root.ID] = activity
			if activity.After(pageMax) {
				pageMax = activity
			}
			if activity.After(newest) {
				newest = activity
			}
		}
		if firstRun {
			// Adopt the channel's current activity as the starting cutoff.
			break
		}
		if !pageMax.After(since) {
			// Graph orders roots by activity, so a page whose newest activity
			// is at or below the checkpoint ends the listing. Emitted-message
			// count is not the signal: an edit-only root can precede an unseen
			// post on the next page.
			break
		}
		endpoint = page.NextLink
	}

	next := checkpoint
	if newest.After(since) {
		next = newest.Format(time.RFC3339Nano)
	} else if firstRun && next == "" {
		// An empty channel still gets a cutoff so the next tick is not a
		// first run that would import whatever arrived meanwhile as history.
		next = time.Now().UTC().Format(time.RFC3339Nano)
	}
	// Roots arrive newest-first; the consumer needs conversation order.
	// Compare parsed times: as strings, "10:00:00Z" sorts before
	// "10:00:00.395Z", which would put a reply ahead of its root.
	sort.SliceStable(messages, func(i, j int) bool {
		a, aok := teamsTime(messages[i].CreatedAt)
		b, bok := teamsTime(messages[j].CreatedAt)
		if !aok || !bok {
			return messages[i].CreatedAt < messages[j].CreatedAt
		}
		return a.Before(b)
	})
	return teams.Batch{Messages: messages, Checkpoint: next}, nil
}

// messageActivity is the time Graph sorts a root by: its last modification
// (a new reply updates the root's thread activity) or its creation.
func messageActivity(m graphTeamsMessage) time.Time {
	modified, hasModified := teamsTime(m.LastModifiedDateTime)
	created, hasCreated := teamsTime(m.CreatedDateTime)
	if hasModified && (!hasCreated || modified.After(created)) {
		return modified
	}
	return created
}

// replies lists one root's replies after since, following nextLink pages.
func (t *TeamsSource) replies(ctx context.Context, rootID string, since time.Time) ([]teams.Message, error) {
	var out []teams.Message
	endpoint := t.channelPath() + "/messages/" + url.PathEscape(rootID) + "/replies"
	for endpoint != "" {
		raw, err := t.client.Get(ctx, endpoint, "application/json")
		if err != nil {
			return nil, err
		}
		var page graphTeamsList
		if err := json.Unmarshal(raw, &page); err != nil {
			return nil, fmt.Errorf("graph teams: decode replies: %w", err)
		}
		for _, r := range page.Value {
			created, ok := teamsTime(r.CreatedDateTime)
			if r.DeletedDateTime != "" || !teams.IngestableType(r.MessageType) || (ok && !created.After(since)) {
				continue
			}
			replyTo := r.ReplyToID
			if replyTo == "" {
				replyTo = rootID
			}
			out = append(out, teamsMessage(r, replyTo))
		}
		endpoint = page.NextLink
	}
	return out, nil
}

// teamsMessage converts a Graph chatMessage to the teams package shape.
func teamsMessage(m graphTeamsMessage, replyTo string) teams.Message {
	if replyTo == "" {
		replyTo = m.ReplyToID
	}
	return teams.Message{
		Ref:       m.ID,
		BodyHTML:  m.Body.Content,
		Author:    teamsAuthor(m),
		CreatedAt: m.CreatedDateTime,
		ReplyToID: replyTo,
	}
}

// teamsTime parses Graph's createdDateTime. An unparseable value is treated as
// unknown so it is ingested rather than silently dropped.
func teamsTime(s string) (time.Time, bool) {
	if s == "" {
		return time.Time{}, false
	}
	t, err := time.Parse(time.RFC3339Nano, s)
	return t, err == nil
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
