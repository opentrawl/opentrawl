package telegram

import (
	"bytes"
	"strings"
	"testing"

	"github.com/gotd/td/telegram/auth"
	"github.com/gotd/td/tgerr"
	"github.com/opentrawl/opentrawl/trawlers/telegram/directmtproto"
	"github.com/opentrawl/opentrawl/trawlkit/render"
)

func TestTelegramConnectTwoStepVerificationErrorRendersActionableMessage(t *testing.T) {
	cases := []struct {
		name         string
		rawErr       error
		wantContains []string
	}{
		{
			name:   "typed error with hint",
			rawErr: &directmtproto.TwoStepVerificationPasswordRequiredError{PasswordHint: "blue notebook"},
			wantContains: []string{
				"Telegram Two-Step Verification is enabled on this account.",
				`Password hint: "blue notebook".`,
				"--password-file FILE (or --password)",
			},
		},
		{
			name:   "typed error without hint",
			rawErr: &directmtproto.TwoStepVerificationPasswordRequiredError{},
			wantContains: []string{
				"Telegram Two-Step Verification is enabled on this account.",
				"--password-file FILE (or --password)",
			},
		},
		{
			name:   "gotd auth.ErrPasswordAuthNeeded",
			rawErr: auth.ErrPasswordAuthNeeded,
			wantContains: []string{
				"Telegram Two-Step Verification is enabled on this account.",
				"--password-file FILE (or --password)",
			},
		},
		{
			name:   "gotd SESSION_PASSWORD_NEEDED RPC error",
			rawErr: tgerr.New(401, "SESSION_PASSWORD_NEEDED"),
			wantContains: []string{
				"Telegram Two-Step Verification is enabled on this account.",
				"--password-file FILE (or --password)",
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			mapped := mapTelegramConnectError(tc.rawErr)
			failure, ok := render.AsCommandFailure(mapped)
			if !ok {
				t.Fatalf("mapped error = %T (%v), want render.CommandFailure", mapped, mapped)
			}
			if got := failure.ErrorDescription().Code; got != render.TrawlerErrorCodeForLibraryWordedOperationFailure {
				t.Fatalf("error description code = %q, want %q", got, render.TrawlerErrorCodeForLibraryWordedOperationFailure)
			}
			var stdout, stderr bytes.Buffer
			out := render.NewTrawlCommandOutput(&stdout, &stderr, "trawl")
			if err := out.WriteCommandFailure(mapped); err != nil {
				t.Fatalf("WriteCommandFailure: %v", err)
			}
			rendered := stderr.String()
			for _, want := range tc.wantContains {
				if !strings.Contains(rendered, want) {
					t.Fatalf("rendered stderr %q does not contain %q", rendered, want)
				}
			}
		})
	}
}
