package api

// ADR-0096 § 2.4's other half of the same seam: the local profile's VERSION
// RESTORE. A restore is a write of a frozen snapshot (ADR-0058), and a snapshot
// that names `os_user` moves the permission axis exactly as a create does, so it
// needs the deployment fact — which no request body carries, because the fact is
// not the client's to state.
//
// agent_profile_versions_test.go proves the store-side refusal (an os_user
// snapshot restored on a deployment that says team is the named 422); what this
// file proves is that the LOCAL wrapper routes the restore through the seam at
// all, and that a store without one is not quietly given a local answer.

import (
	"context"
	"net/http"
	"testing"
)

// cnvRestoringStore is the profile store with ADR-0096's local-restore seam on
// it — exactly what postgres.APIConversationStore implements. The wrapper's
// other arm (a store with NO seam) is the same type without the method: what a
// store that cannot take the fact must still get is its own team answer.
type cnvRestoringStore struct {
	*cnvFakeStore
	// localFlags records the fact each restore arrived with, in call order.
	localFlags []bool
}

func (s *cnvRestoringStore) RestoreAgentProfileVersionLocal(ctx context.Context, c Caller, profileID string, version int, local bool) (AgentProfileView, int, error) {
	s.localFlags = append(s.localFlags, local)
	// The snapshot the seam writes is the fake's own version-1 state, which is
	// what the plain method re-lands; the fact is the subject here, not the body.
	return s.RestoreAgentProfileVersion(ctx, c, profileID, version)
}

func TestLocalProfileStoreRestoreUsesTheSeam(t *testing.T) {
	t.Run("a local restore arrives with the fact, and only through the wrapper", func(t *testing.T) {
		store := &cnvRestoringStore{cnvFakeStore: cnvNewFakeStore()}
		s := New(Config{
			ReplicaName: "local", Version: "dev", PublicURL: "http://localhost:8080",
			Logger: discardLogger(), LocalProfile: true,
		}, fakeReadiness{expected: 3}, profAdminCaller("admin"), nil)
		// Exactly serveStack's shape (cmd/communication/serve.go's profileStoreFor):
		// the route's profile store is the store WITH the deployment fact.
		RegisterConversations(s, store.cnvFakeStore, LocalProfileStore(store), &cnvFakeStream{})

		rec := profSend(t, s, http.MethodPost, profURL+"/"+cnvTProfile+"/versions/1/restore", nil)
		if rec.Code != http.StatusOK {
			t.Fatalf("local POST restore = %d, want 200 (%s)", rec.Code, rec.Body)
		}
		if len(store.localFlags) != 1 || !store.localFlags[0] {
			t.Fatalf("restore calls = %+v, want one restore carrying the local fact (guard 1 armed the create; the restore is the same guard)", store.localFlags)
		}
	})

	t.Run("a team-built server restores without the fact at all", func(t *testing.T) {
		store := &cnvRestoringStore{cnvFakeStore: cnvNewFakeStore()}
		s := New(Config{
			ReplicaName: "replica-a", Version: "dev", PublicURL: "http://localhost:8080",
			Logger: discardLogger(),
		}, fakeReadiness{expected: 3}, profAdminCaller("admin"), nil)
		// Unwrapped, the way every team replica mounts it: the seam is never even
		// consulted, so an os_user snapshot stays the store's own refusal.
		RegisterConversations(s, store.cnvFakeStore, store.cnvFakeStore, &cnvFakeStream{})
		rec := profSend(t, s, http.MethodPost, profURL+"/"+cnvTProfile+"/versions/1/restore", nil)
		if rec.Code != http.StatusOK {
			t.Fatalf("team POST restore = %d, want 200 (%s)", rec.Code, rec.Body)
		}
		if len(store.localFlags) != 0 {
			t.Errorf("a team mount reached the local-restore seam %+v times, want 0", store.localFlags)
		}
		if len(store.cnvFakeStore.restoredVersions) != 1 {
			t.Errorf("restores = %+v, want the plain team restore to have run", store.cnvFakeStore.restoredVersions)
		}
	})

	t.Run("a wrapped store with no seam keeps its own team answer", func(t *testing.T) {
		// The wrapper must not invent a seam for a store that has none: guard 1
		// stays the store's own write-side rule, and the local server's answer is
		// the wrapped store's team refusal, not a silent admission.
		plain := cnvNewFakeStore()
		wrapped := LocalProfileStore(plain)
		if _, _, err := wrapped.RestoreAgentProfileVersion(t.Context(), Caller{OrganizationID: "o-1"}, cnvTProfile, 1); err != nil {
			t.Fatalf("restore through the wrapper: %v", err)
		}
		if len(plain.restoredVersions) != 1 {
			t.Errorf("restores = %+v, want the wrapped store's own team restore", plain.restoredVersions)
		}
	})
}
