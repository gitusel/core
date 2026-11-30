package services

import (
	"strings"
	"testing"

	"windshift/internal/models"
)

func TestGraphSecretEncryptBlankPreserveAndIdentityChange(t *testing.T) {
	svc := &ChannelConfigUpdateService{secret: func(value string) (string, error) {
		return "enc:" + value, nil
	}}
	incoming := map[string]any{
		"graph_tenant_id":     "tenant",
		"graph_client_id":     "client",
		"graph_client_secret": "plain-secret",
		"graph_from_email":    "box@contoso.example",
	}
	if err := svc.encryptSecrets(incoming); err != nil {
		t.Fatal(err)
	}
	if incoming["graph_client_secret"] != "enc:plain-secret" {
		t.Fatalf("encrypted secret = %#v", incoming["graph_client_secret"])
	}

	stored := `{"graph_tenant_id":"tenant","graph_client_id":"client","graph_client_secret":"enc:stored","graph_from_email":"box@contoso.example"}`
	merged, _, err := mergeChannelConfig(stored, map[string]any{"graph_client_secret": ""})
	if err != nil {
		t.Fatal(err)
	}
	if merged["graph_client_secret"] != "enc:stored" {
		t.Fatalf("blank edit replaced stored secret with %#v", merged["graph_client_secret"])
	}

	merged, _, err = mergeChannelConfig(stored, map[string]any{
		"graph_client_id":     "other-client",
		"graph_client_secret": "",
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := merged["graph_client_secret"]; ok {
		t.Fatalf("identity change kept the previous secret: %#v", merged["graph_client_secret"])
	}
}

func TestValidateGraphEnableRequiresGraphFields(t *testing.T) {
	err := validateGraphEnable(&models.ChannelConfig{
		GraphTenantID:     "tenant",
		GraphClientID:     "client",
		GraphClientSecret: "enc:stored",
	})
	if err == nil || !strings.Contains(err.Error(), "from address") {
		t.Fatalf("missing from address: %v", err)
	}

	channel := &models.Channel{Type: "graph", Status: "enabled"}
	err = validateEnabledChannel(channel, &models.ChannelConfig{
		GraphTenantID:     "tenant",
		GraphClientID:     "client",
		GraphClientSecret: "enc:stored",
		GraphFromEmail:    "not-an-email",
	}, nil)
	if err == nil || !strings.Contains(err.Error(), "bare email") {
		t.Fatalf("invalid from address: %v", err)
	}

	err = validateEnabledChannel(channel, &models.ChannelConfig{
		GraphTenantID:     "tenant",
		GraphClientID:     "client",
		GraphClientSecret: "enc:stored",
		GraphFromEmail:    "box@contoso.example",
	}, nil)
	if err != nil {
		t.Fatal(err)
	}
}

func TestValidateGraphEnableEndpointOverrides(t *testing.T) {
	base := models.ChannelConfig{
		GraphTenantID:     "tenant",
		GraphClientID:     "client",
		GraphClientSecret: "enc:stored",
		GraphFromEmail:    "box@contoso.example",
	}

	// Blank endpoints keep the standard Microsoft 365 cloud.
	if err := validateGraphEnable(&base); err != nil {
		t.Fatalf("blank endpoints rejected: %v", err)
	}

	for _, tc := range []struct {
		name    string
		baseURL string
		token   string
		wantErr bool
	}{
		{name: "gcc high", baseURL: "https://graph.microsoft.us/v1.0", token: "https://login.microsoftonline.us"},
		{name: "dod", baseURL: "https://dod-graph.microsoft.us/v1.0", token: "https://login.microsoftonline.us"},
		{name: "api only", baseURL: "https://graph.microsoft.us/v1.0"},
		{name: "cleartext", baseURL: "http://graph.microsoft.us/v1.0", wantErr: true},
		{name: "relative", token: "/oauth2/token", wantErr: true},
		{name: "query", baseURL: "https://graph.microsoft.us/v1.0?x=1", wantErr: true},
		{name: "userinfo", baseURL: "https://user:pass@graph.microsoft.us/v1.0", wantErr: true},
		{name: "fragment", token: "https://login.microsoftonline.us/#x", wantErr: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg := base
			cfg.GraphBaseURL = tc.baseURL
			cfg.GraphTokenURL = tc.token
			err := validateGraphEnable(&cfg)
			if tc.wantErr && err == nil {
				t.Fatal("expected rejection")
			}
			if !tc.wantErr && err != nil {
				t.Fatalf("unexpected rejection: %v", err)
			}
		})
	}
}

func TestGraphCloudChangeDiscardsStoredSecret(t *testing.T) {
	stored := `{"graph_tenant_id":"tenant","graph_client_id":"client","graph_client_secret":"enc:stored","graph_from_email":"box@contoso.example","graph_base_url":"https://graph.microsoft.us/v1.0"}`

	// Re-saving the same cloud keeps the ciphertext when the secret is blank.
	merged, _, err := mergeChannelConfig(stored, map[string]any{"graph_client_secret": ""})
	if err != nil {
		t.Fatal(err)
	}
	if merged["graph_client_secret"] != "enc:stored" {
		t.Fatalf("unchanged cloud replaced the stored secret: %#v", merged["graph_client_secret"])
	}

	// Switching clouds points at a different app registration, so the old
	// secret cannot be reused.
	merged, _, err = mergeChannelConfig(stored, map[string]any{
		"graph_client_secret": "",
		"graph_token_url":     "https://login.microsoftonline.us",
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := merged["graph_client_secret"]; ok {
		t.Fatalf("cloud change kept the previous secret: %#v", merged["graph_client_secret"])
	}
}

func TestGraphEndpointSlashOnlyEditKeepsStoredSecret(t *testing.T) {
	stored := `{"graph_tenant_id":"tenant","graph_client_id":"client","graph_client_secret":"enc:stored","graph_from_email":"box@contoso.example","graph_base_url":"https://graph.microsoft.us/v1.0"}`
	merged, _, err := mergeChannelConfig(stored, map[string]any{
		"graph_client_secret": "",
		// Same endpoint, trailing slash added: not a cloud switch.
		"graph_base_url": "https://graph.microsoft.us/v1.0/",
	})
	if err != nil {
		t.Fatal(err)
	}
	if merged["graph_client_secret"] != "enc:stored" {
		t.Fatalf("slash-only edit discarded the stored secret: %#v", merged["graph_client_secret"])
	}
}
