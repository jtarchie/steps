package shell

import (
	"errors"
	"reflect"
	"testing"

	"github.com/landlock-lsm/go-landlock/landlock"
)

// A test binary never registers; SandboxAvailable refusing too is what lets a default-fenced guard degrade rather than error.
func TestLandlockRefusesAnUnregisteredBinary(t *testing.T) {
	t.Parallel()

	_, err := landlockBox{}.command(sandboxPolicy{network: true}, []string{"sh", "-c", ":"})
	if !errors.Is(err, errNoSandboxHelper) {
		t.Errorf("command = %v; want errNoSandboxHelper", err)
	}

	err = SandboxAvailable()
	if !errors.Is(err, errNoSandboxHelper) {
		t.Errorf("SandboxAvailable = %v; want errNoSandboxHelper", err)
	}
}

// A fence lists the ancestors of every hidden path, and the state database's are another test's or run's temp dirs, which may be removed between the listing and the rule: a rule that errors on a missing path fails the helper, and a guard's probe reads that as could-not-run (#371). No rule is strictly less access.
func TestEveryLandlockRuleIgnoresAMissingPath(t *testing.T) {
	t.Parallel()

	for access := listDir; access <= writeFile; access++ {
		rule, ok := landlockRule(landlockGrant{path: "/nonexistent", access: access}).(landlock.FSRule)
		if !ok {
			t.Fatalf("access %d is not a path rule", access)
		}

		if !reflect.DeepEqual(rule, rule.IgnoreIfMissing()) {
			t.Errorf("access %d: a missing path fails the whole fence rather than granting nothing", access)
		}
	}
}
