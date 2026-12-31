package storetest

// webhook_deliveries: a delivery is a version, and its payload lives and dies with it.

import (
	"fmt"
	"slices"
	"testing"

	"github.com/jtarchie/steps/internal/store"
)

func delivery(id string) store.Delivery {
	return store.Delivery{
		Version: map[string]any{"id": id, "event": "push"},
		Body:    []byte(`{"after":"` + id + `"}`),
		Headers: map[string]string{"x-github-event": "push"},
	}
}

func pendingJobs(t *testing.T, st store.Store) []string {
	t.Helper()

	rows, err := st.ListTriggerQueue(ctxFor(t), 100)
	if err != nil {
		t.Fatal(err)
	}

	var pending []string

	for _, row := range rows {
		if row.Status == "pending" {
			pending = append(pending, row.JobName)
		}
	}

	return pending
}

func encoded(t *testing.T, version map[string]any) store.VersionKey {
	t.Helper()

	encoded, err := store.EncodeVersion(version)
	if err != nil {
		t.Fatal(err)
	}

	return encoded
}

func recordedPayload(t *testing.T, st store.Store, version store.VersionKey) (store.Delivery, bool) {
	t.Helper()

	got, found, err := st.Delivery(ctxFor(t), "push", version)
	if err != nil {
		t.Fatal(err)
	}

	return got, found
}

// TestADeliveryIsAVersionWithItsPayload: the delivery is filed as history a job reads, and its payload is kept beside it.
func (s suite) TestADeliveryIsAVersionWithItsPayload(t *testing.T) {
	t.Parallel()

	ctx := ctxFor(t)
	st := s.open(t, "test")

	recorded, err := st.RecordDelivery(ctx, "push", delivery("a"), store.Dispatch{Jobs: []string{"build"}}, 0)
	if err != nil || !recorded {
		t.Fatalf("recorded=%v err=%v, want a first delivery recorded", recorded, err)
	}

	version := encoded(t, delivery("a").Version)

	versions, err := st.ResourceVersionsJSON(ctx, "push")
	if err != nil || len(versions) != 1 || versions[0] != version {
		t.Errorf("versions = %v (err %v), want the delivery as the resource's one version: a job reads history, and without from_check a get would go looking for a check", versions, err)
	}

	got, found := recordedPayload(t, st, version)
	if !found || string(got.Body) != `{"after":"a"}` || got.Headers["x-github-event"] != "push" {
		t.Errorf("payload = %+v found=%v, want the body and headers as delivered", got, found)
	}
}

// TestADeliveryDispatchesInTheSameCall: the jobs and the current version move with the record, not after it, so no failure between them can leave a delivery recorded and never built.
func (s suite) TestADeliveryDispatchesInTheSameCall(t *testing.T) {
	t.Parallel()

	ctx := ctxFor(t)
	st := s.open(t, "test")

	_, err := st.RecordDelivery(ctx, "push", delivery("a"), store.Dispatch{Jobs: []string{"build", "deploy"}}, 0)
	if err != nil {
		t.Fatal(err)
	}

	pending := pendingJobs(t, st)
	slices.Sort(pending)

	if !slices.Equal(pending, []string{"build", "deploy"}) {
		t.Errorf("pending = %v, want every job it triggers queued by the same call", pending)
	}

	version := encoded(t, delivery("a").Version)

	checked, found, err := st.LastChecked(ctx, "push")
	if err != nil || !found || checked.Version != version {
		t.Errorf("current version = %q (found=%v err=%v), want the delivery: it is what the resource page shows", checked.Version, found, err)
	}
}

// TestARedeliveryChangesNothing: a sender retrying, or somebody pressing redeliver, lands on the version already recorded and queues nothing.
func (s suite) TestARedeliveryChangesNothing(t *testing.T) {
	t.Parallel()

	ctx := ctxFor(t)
	st := s.open(t, "test")

	_, err := st.RecordDelivery(ctx, "push", delivery("a"), store.Dispatch{Jobs: []string{"build"}}, 0)
	if err != nil {
		t.Fatal(err)
	}

	_, found, err := st.ClaimNextJob(ctx)
	if err != nil || !found {
		t.Fatalf("claim: found=%v err=%v", found, err)
	}

	again := delivery("a")
	again.Body = []byte("replayed")

	recorded, err := st.RecordDelivery(ctx, "push", again, store.Dispatch{Jobs: []string{"build"}}, 0)
	if err != nil {
		t.Fatal(err)
	}

	if recorded {
		t.Error("a redelivery reported as new")
	}

	if pending := pendingJobs(t, st); len(pending) != 0 {
		t.Errorf("pending = %v after a redelivery, want nothing queued", pending)
	}

	got, _ := recordedPayload(t, st, encoded(t, again.Version))
	if string(got.Body) != `{"after":"a"}` {
		t.Errorf("payload = %s, want the first delivery's: the version a job may already have built must keep meaning what it meant", got.Body)
	}
}

// TestPruningAVersionTakesItsPayload: version_history: is the only bound on stored payloads, which may carry personal data.
func (s suite) TestPruningAVersionTakesItsPayload(t *testing.T) {
	t.Parallel()

	ctx := ctxFor(t)
	st := s.open(t, "test")

	for _, id := range []string{"a", "b"} {
		_, err := st.RecordDelivery(ctx, "push", delivery(id), store.Dispatch{}, 1)
		if err != nil {
			t.Fatal(err)
		}
	}

	if _, found := recordedPayload(t, st, encoded(t, delivery("a").Version)); found {
		t.Error("the pruned version's payload is still stored")
	}

	if _, found := recordedPayload(t, st, encoded(t, delivery("b").Version)); !found {
		t.Error("the newest delivery's payload was pruned, want kept")
	}
}

// TestADeliveryUnderZeroHistoryPrunesNothing: version_history: 0 means no limit for a webhook resource too, not the default cap.
func (s suite) TestADeliveryUnderZeroHistoryPrunesNothing(t *testing.T) {
	t.Parallel()

	ctx := ctxFor(t)
	st := s.open(t, "test")

	// Filed by earlier calls: a prune never touches the version the current call reports, so only these can show a cap.
	const perCheck = 200

	for check := range store.DefaultResourceVersionCap / perCheck {
		versions := make([]map[string]any, 0, perCheck)
		for i := range perCheck {
			versions = append(versions, map[string]any{"id": fmt.Sprintf("v%04d", check*perCheck+i)})
		}

		_, err := st.RecordVersions(ctx, "push", versions, 0)
		if err != nil {
			t.Fatalf("RecordVersions: %v", err)
		}
	}

	_, err := st.RecordDelivery(ctx, "push", delivery("over"), store.Dispatch{}, 0)
	if err != nil {
		t.Fatal(err)
	}

	orders, err := st.VersionOrders(ctx, "push")
	if err != nil {
		t.Fatal(err)
	}

	if len(orders) != store.DefaultResourceVersionCap+1 {
		t.Errorf("kept %d versions after a delivery under version_history: 0, want all %d", len(orders), store.DefaultResourceVersionCap+1)
	}
}

// TestAHeldDeliveryIsRecordedButNotDispatched: a paused pipeline keeps the delivery and leaves the current version behind it, which is how the first poll after unpause knows there is something to build.
func (s suite) TestAHeldDeliveryIsRecordedButNotDispatched(t *testing.T) {
	t.Parallel()

	ctx := ctxFor(t)
	st := s.open(t, "test")

	recorded, err := st.RecordDelivery(ctx, "push", delivery("a"), store.Dispatch{Jobs: []string{"build"}, Held: true}, 0)
	if err != nil || !recorded {
		t.Fatalf("recorded=%v err=%v, want the delivery kept", recorded, err)
	}

	if pending := pendingJobs(t, st); len(pending) != 0 {
		t.Errorf("pending = %v, want nothing queued while held", pending)
	}

	_, found, err := st.LastChecked(ctx, "push")
	if err != nil {
		t.Fatal(err)
	}

	if found {
		t.Error("a held delivery moved the current version; the poll after unpause would see nothing to dispatch")
	}
}

// TestAReplayedDeliveryIsADuplicateAfterItsVersionIsPruned: the version was the only memory of a delivery, so a captured one built again as soon as version_history: moved past it.
func (s suite) TestAReplayedDeliveryIsADuplicateAfterItsVersionIsPruned(t *testing.T) {
	t.Parallel()

	ctx := ctxFor(t)
	st := s.open(t, "test")

	signed := func(id, once string) store.Delivery {
		one := delivery(id)
		one.Once = once

		return one
	}

	for _, tc := range []struct {
		why      string
		delivery store.Delivery
		want     bool
	}{
		{"the first", signed("a", ""), true},
		{"a newer one, which prunes it", signed("b", ""), true},
		{"the first, replayed", signed("a", ""), false},
		{"a dated one", signed("c", "100:body"), true},
		{"the same signed text under another id", signed("d", "100:body"), false},
		{"that id, on a delivery of its own", signed("d", "101:body"), true},
	} {
		recorded, err := st.RecordDelivery(ctx, "push", tc.delivery, store.Dispatch{}, 1)
		if err != nil {
			t.Fatalf("%s: %v", tc.why, err)
		}

		if recorded != tc.want {
			t.Errorf("%s: recorded = %v, want %v", tc.why, recorded, tc.want)
		}
	}

	versions, err := st.ResourceVersionsJSON(ctx, "push")
	if err != nil || !slices.Equal(versions, []store.VersionKey{encoded(t, delivery("d").Version)}) {
		t.Errorf("versions = %v (err %v), want the last delivery alone: a refused replay leaves no version behind", versions, err)
	}

	recorded, err := s.open(t, "other").RecordDelivery(ctx, "push", signed("a", "100:body"), store.Dispatch{}, 1)
	if err != nil || !recorded {
		t.Errorf("another pipeline's first delivery: recorded=%v err=%v, want its own memory", recorded, err)
	}
}
