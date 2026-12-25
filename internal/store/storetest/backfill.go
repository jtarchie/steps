package storetest

import (
	"context"
	"slices"
	"testing"

	"github.com/jtarchie/steps/internal/store"
)

func ref(name string) map[string]any { return map[string]any{"ref": name} }

// ordersOf is the check order of each named version, failing for one that is not filed.
func ordersOf(ctx context.Context, t *testing.T, st store.Store, names ...string) []int64 {
	t.Helper()

	filed, err := st.VersionOrders(ctx, "repo")
	if err != nil {
		t.Fatalf("VersionOrders: %v", err)
	}

	orders := make([]int64, 0, len(names))

	for _, name := range names {
		key, err := store.EncodeVersion(ref(name))
		if err != nil {
			t.Fatalf("EncodeVersion(%s): %v", name, err)
		}

		order, ok := filed[key]
		if !ok {
			t.Fatalf("version %s is not filed among %d", name, len(filed))
		}

		orders = append(orders, order)
	}

	return orders
}

func ascending(orders []int64) bool {
	return slices.IsSorted(orders) && len(slices.Compact(slices.Clone(orders))) == len(orders)
}

// TestBackfilledVersionsSitBelowWhatIsFiled: a check from an older version (#418) files what it reports ahead of the first filed version, in report order, under everything filed. Nothing filed moves, so latest stays latest; what the report holds past a filed version is the next ordinary check's to file.
func (s suite) TestBackfilledVersionsSitBelowWhatIsFiled(t *testing.T) {
	t.Parallel()

	ctx := ctxFor(t)
	st := s.open(t, "test")

	_, err := st.RecordVersions(ctx, "repo", []map[string]any{ref("c"), ref("d")}, 0)
	if err != nil {
		t.Fatalf("RecordVersions: %v", err)
	}

	before := ordersOf(ctx, t, st, "c", "d")
	report := []map[string]any{ref("a"), ref("b"), ref("c"), ref("d"), ref("e")}

	added, err := st.BackfillVersions(ctx, "repo", report)
	if err != nil || added != 2 {
		t.Fatalf("BackfillVersions = %d, %v, want the two versions ahead of the first filed one", added, err)
	}

	again, err := st.BackfillVersions(ctx, "repo", report)
	if err != nil || again != 0 {
		t.Errorf("a second backfill of the same report filed %d, %v, want none", again, err)
	}

	after := ordersOf(ctx, t, st, "a", "b", "c", "d")
	if !ascending(after) || !slices.Equal(after[2:], before) {
		t.Errorf("orders of a, b, c, d = %v, want ascending with c and d unmoved from %v", after, before)
	}

	requireBackfillLeftLatestAlone(ctx, t, st, s.open(t, "other"))
}

func requireBackfillLeftLatestAlone(ctx context.Context, t *testing.T, st, other store.Store) {
	t.Helper()

	filed, err := st.VersionOrders(ctx, "repo")
	if err != nil || len(filed) != 4 {
		t.Errorf("%d versions filed, %v, want four: e sits past a filed version and is not a backfill's to file", len(filed), err)
	}

	want, err := store.EncodeVersion(ref("d"))
	if err != nil {
		t.Fatalf("EncodeVersion: %v", err)
	}

	newest, found, err := st.NewestVersion(ctx, "repo")
	if err != nil || !found || newest != want {
		t.Errorf("NewestVersion = %s, %v, %v, want d: a backfill must not change latest", newest, found, err)
	}

	theirs, err := other.VersionOrders(ctx, "repo")
	if err != nil || len(theirs) != 0 {
		t.Errorf("another pipeline holds %d of these versions, %v", len(theirs), err)
	}
}

// TestABackfillOfAResourceNothingFiledKeepsReportOrder: with no filed version to sit below, the whole report is filed, oldest lowest.
func (s suite) TestABackfillOfAResourceNothingFiledKeepsReportOrder(t *testing.T) {
	t.Parallel()

	ctx := ctxFor(t)
	st := s.open(t, "test")

	added, err := st.BackfillVersions(ctx, "repo", []map[string]any{ref("x"), ref("y"), ref("x")})
	if err != nil || added != 2 {
		t.Fatalf("BackfillVersions = %d, %v, want both versions, the repeat once", added, err)
	}

	if orders := ordersOf(ctx, t, st, "x", "y"); !ascending(orders) {
		t.Errorf("orders of x, y = %v, want x below y", orders)
	}
}
