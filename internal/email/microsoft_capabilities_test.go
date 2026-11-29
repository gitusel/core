package email

import (
	"context"
	"errors"
	"strings"
	"testing"

	"windshift/internal/mailbox"
	"windshift/internal/models"
	"windshift/internal/teams"
)

// TestMicrosoftProviderOffersBothGraphWorkloads pins the provider shape now
// that Graph serves more than mail: one Microsoft app registration backs
// several workloads, and each is an optional capability rather than a widening
// of the mailbox contract. Teams is declared here even before it is
// implemented, so no caller can assume "Graph provider" means "mail provider"
// and so adding SharePoint files later is a third capability, not a redesign.
func TestMicrosoftProviderOffersBothGraphWorkloads(t *testing.T) {
	p := NewMicrosoftProvider("client", "secret", "tenant", nil)
	var provider Provider = p

	if _, ok := provider.(mailbox.Provider); !ok {
		t.Fatal("MicrosoftProvider must offer the mailbox capability for mail")
	}
	if _, ok := provider.(teams.Provider); !ok {
		t.Fatal("MicrosoftProvider must offer the Teams capability")
	}
}

// TestMicrosoftProviderTeamsRequiresChannelIds pins that the Teams capability
// is no longer a placeholder: it now reaches Graph, so a missing team or channel
// id is a configuration error, not "not implemented". A source is never returned
// alongside an error, because a caller could then poll a channel that delivers
// nothing.
func TestMicrosoftProviderTeamsRequiresChannelIds(t *testing.T) {
	p := NewMicrosoftProvider("client", "secret", "tenant", nil)
	teamsProvider, ok := any(p).(teams.Provider)
	if !ok {
		t.Fatal("MicrosoftProvider does not offer the Teams capability")
	}

	src, err := teamsProvider.OpenChannel(context.Background(), &models.ChannelConfig{
		GraphTenantID:     "tenant",
		GraphClientID:     "client",
		GraphClientSecret: "secret",
	}, teams.ChannelRef{})
	if err == nil {
		t.Fatal("OpenChannel accepted a channel ref with no team or channel id")
	}
	if errors.Is(err, teams.ErrNotAvailable) {
		t.Fatalf("err = %v; the Teams workload is implemented, so this must not report ErrNotAvailable", err)
	}
	if src != nil {
		t.Fatalf("OpenChannel returned a %T source alongside its error", src)
	}
}

// TestTeamsProviderDoesNotNeedMailConfig keeps the capabilities independent: a
// Teams channel must not require a mail-from address it will never use. The
// failure here is the missing team/channel ids, never a mail-only field.
func TestTeamsProviderDoesNotNeedMailConfig(t *testing.T) {
	p := NewMicrosoftProvider("client", "secret", "tenant", nil)
	teamsProvider, ok := any(p).(teams.Provider)
	if !ok {
		t.Fatal("MicrosoftProvider does not offer the Teams capability")
	}
	src, err := teamsProvider.OpenChannel(context.Background(), &models.ChannelConfig{
		GraphTenantID:     "tenant",
		GraphClientID:     "client",
		GraphClientSecret: "secret",
		TeamsTeamID:       "team-id",
		TeamsChannelID:    "19:abc@thread.tacv2",
		// GraphFromEmail deliberately absent: it is a mail-only field.
	}, teams.ChannelRef{TeamID: "team-id", ChannelID: "19:abc@thread.tacv2"})
	if err == nil {
		t.Fatal("OpenChannel reached production Graph with placeholder credentials")
	}
	if strings.Contains(strings.ToLower(err.Error()), "from") {
		t.Fatalf("err = %v; Teams must not validate mail-only fields", err)
	}
	if src != nil {
		t.Fatalf("OpenChannel returned a %T source alongside its error", src)
	}
}
