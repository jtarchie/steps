package web

import (
	"errors"
	"strings"
	"testing"
	"time"

	"golang.org/x/crypto/bcrypt"
)

func TestAnHtpasswdFileSkipsCommentsAndBlankLines(t *testing.T) {
	t.Parallel()

	hash := mustHash(t, "pw")

	users, err := ParseLocalUsers(strings.NewReader("# operators\n\nalex:" + hash + "\n  sam:" + hash + "  \n"))
	if err != nil || len(users) != 2 || users[0].Name != "alex" || users[1].Name != "sam" {
		t.Fatalf("ParseLocalUsers = %+v, %v; want alex and sam", users, err)
	}
}

func TestAPlainPasswordIsRefusedWithoutBeingRepeated(t *testing.T) {
	t.Parallel()

	_, err := ParseLocalUsers(strings.NewReader("alex:" + mustHash(t, "pw") + "\nsam:hunter2\n"))
	if !errors.Is(err, ErrPlainPassword) || !strings.Contains(err.Error(), "line 2") || strings.Contains(err.Error(), "hunter2") {
		t.Fatalf("err = %v; want ErrPlainPassword naming line 2 and not the password", err)
	}

	for _, entry := range []string{"no-colon", ":" + mustHash(t, "pw")} {
		_, err := ParseLocalUser(entry)
		if err == nil {
			t.Errorf("ParseLocalUser(%q) accepted an entry with no name", entry)
		}
	}
}

func TestAVerifiedPairSkipsBcryptUntilItExpires(t *testing.T) {
	t.Parallel()

	now := time.Unix(1_700_000_000, 0)
	auth := &basicAuth{users: map[string][]byte{"alex": []byte(mustHash(t, "pw"))}}
	auth.seen.now = func() time.Time { return now }

	if auth.matches("alex", "wrong") || !auth.matches("alex", "pw") {
		t.Fatal("bcrypt must decide the first check")
	}

	// The hash goes; only the cache can still answer.
	auth.users["alex"] = []byte(mustHash(t, "changed"))

	if !auth.matches("alex", "pw") {
		t.Error("a pair verified a moment ago was checked again")
	}

	now = now.Add(verifiedTTL + time.Second)

	if auth.matches("alex", "pw") {
		t.Error("a verified pair outlived verifiedTTL")
	}
}

func TestAnUnknownNameIsRefused(t *testing.T) {
	t.Parallel()

	auth := &basicAuth{users: map[string][]byte{"alex": []byte(mustHash(t, "pw"))}}
	if auth.matches("nobody", "pw") {
		t.Error("an unknown name was accepted")
	}
}

func TestAnUnknownNameCostsWhatAWrongPasswordDoes(t *testing.T) {
	t.Parallel()

	cost, err := bcrypt.Cost(timingHash)
	if err != nil || cost != bcrypt.DefaultCost {
		t.Fatalf("bcrypt.Cost(timingHash) = %d, %v; want %d, or a miss is faster than a wrong password and names which users exist", cost, err, bcrypt.DefaultCost)
	}

	// Cost reads only the prefix: a literal with a corrupt salt passes it, and then every compare fails at decoding, before any hashing.
	err = bcrypt.CompareHashAndPassword(timingHash, []byte("not-it"))
	if !errors.Is(err, bcrypt.ErrMismatchedHashAndPassword) {
		t.Fatalf("comparing against timingHash = %v, want a mismatch reached by hashing", err)
	}
}

// An operator's htpasswd picks each hash's cost, so a cost-5 account answered a wrong password in 2ms where an unknown name took 44.
func TestAnUnknownNameCostsTheMostAnyAccountDoes(t *testing.T) {
	t.Parallel()

	auth := &basicAuth{users: map[string][]byte{
		"cheap": []byte("$2a$05$" + strings.Repeat("a", 53)),
		"dear":  []byte("$2a$12$" + strings.Repeat("a", 53)),
	}}

	for name, want := range map[string][2]int{"cheap": {5, 12}, "dear": {12, 12}, "nobody": {0, 12}} {
		if own, most := auth.costs(name); own != want[0] || most != want[1] {
			t.Errorf("costs(%s) = %d, %d; want %v", name, own, most, want)
		}
	}

	if _, most := (&basicAuth{}).costs("nobody"); most != bcrypt.DefaultCost {
		t.Errorf("with no hashed account the cost is %d, want the default", most)
	}

	cost, err := bcrypt.Cost(timingHashAt(5))
	if err != nil || cost != 5 {
		t.Fatalf("timingHashAt(5) costs %d, %v", cost, err)
	}

	err = bcrypt.CompareHashAndPassword(timingHashAt(5), []byte("not-it"))
	if !errors.Is(err, bcrypt.ErrMismatchedHashAndPassword) {
		t.Fatalf("comparing against timingHashAt(5) = %v, want a mismatch reached by hashing", err)
	}
}

func mustHash(t *testing.T, password string) string {
	t.Helper()

	hash, err := bcrypt.GenerateFromPassword([]byte(password), bcrypt.MinCost)
	if err != nil {
		t.Fatal(err)
	}

	return string(hash)
}
