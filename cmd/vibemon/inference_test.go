package main

import (
	"context"
	"errors"
	"net/http"
	"testing"

	"github.com/mxcd/vibemon/internal/core"
)

// The proxy learns a key's user and the accounts that user may use from the database: a key
// without the inference scope is refused, a share taken back narrows the next lookup.
func TestKeyAdmissionAnswersFromTheDatabase(t *testing.T) {
	app := startTestApplication(t, "")
	ada, bob, carol := app.signIn(t, "ada"), app.signIn(t, "bob"), app.signIn(t, "carol")
	admission := keyAdmission(app.services)
	ctx := context.Background()

	var added struct {
		ID string `json:"id"`
	}
	bob.must(http.MethodPost, "/api/v1/accounts", map[string]any{"kind": "claude", "method": "key", "credential": "sk-ant-api03-x",
		"name": "bobs-key"}, http.StatusCreated, &added)
	carolID := carol.me()
	inference, readOnly := carol.withKey("inference"), carol.withKey("read")
	if !admission.LooksLikeKey(inference.key) || admission.LooksLikeKey("vmt_"+inference.key[4:]) {
		t.Fatal("LooksLikeKey")
	}
	grant, err := admission.Resolve(ctx, inference.key)
	if err != nil || grant.UserID != carolID || grant.KeyID == "" || grant.Pooled {
		t.Fatalf("Resolve: %+v %v", grant, err)
	}
	if _, err := admission.Resolve(ctx, readOnly.key); !errors.Is(err, core.ErrKeyNotForInference) {
		t.Fatalf("a read key: %v", err)
	}
	if _, err := admission.Resolve(ctx, "vmk_00112233445566778899aabbccddeeff."+inference.key[37:]); !errors.Is(err, core.ErrKeyRefused) {
		t.Fatalf("an unknown key: %v", err)
	}
	if usable, err := admission.Usable(ctx, carolID); err != nil || len(usable) != 0 || usable == nil {
		t.Fatalf("carol before the share: %v, %v", usable, err)
	}
	bob.must(http.MethodPost, "/api/v1/accounts/"+added.ID+"/shares", map[string]any{"userId": carolID}, http.StatusNoContent, nil)
	if usable, _ := admission.Usable(ctx, carolID); !usable[added.ID] {
		t.Fatalf("carol after the share: %v", usable)
	}
	if usable, err := admission.Usable(ctx, ada.me()); err != nil || usable != nil {
		t.Fatalf("an admin uses every account (nil): %v, %v", usable, err)
	}
}
