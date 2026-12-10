package venue

// Verifying a machine that has never been seen before.

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"encoding/pem"
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"golang.org/x/crypto/ssh"
	"golang.org/x/crypto/ssh/knownhosts"

	"github.com/jtarchie/steps/internal/shell"
	"github.com/jtarchie/steps/internal/testsshd"
)

// TestWorkerHostKeyPinIsDialable is the case known_hosts cannot serve: a
// machine that did not exist a minute ago.
//
// Host keys are always checked, and the answer for a known machine is
// known_hosts — "ssh to it once and you have an entry". A venue acquired on
// demand has no once: it is created, used, and destroyed, and whatever
// attested its key did so out of band. A fingerprint on the mapping is that
// attestation, carried the same way every other per-worker connection detail
// is.
func TestWorkerHostKeyPinIsDialable(t *testing.T) {
	server := newTestSSHD(t)

	mapping := server.URLWithHostKeyPin(t)

	worker, err := ParseWorker(mapping)
	if err != nil {
		t.Fatalf("ParseWorker(%q): %v", mapping, err)
	}

	if worker.HostKey == "" {
		t.Fatal("the mapping carried no pin")
	}

	runner := pinnedRunner(t, mapping, t.TempDir())

	out, err := shell.RunCapture(context.Background(), runner, "echo pinned")
	if err != nil {
		t.Fatalf("running against a pinned worker: %v", err)
	}

	if !strings.Contains(string(out), "pinned") {
		t.Errorf("output = %q, want the command's own", out)
	}
}

// TestWorkerHostKeyPinRefusesAnotherMachine is the whole point of a pin: it
// has to be able to say no. A pin that accepted any key would be
// InsecureIgnoreHostKey with a longer spelling.
func TestWorkerHostKeyPinRefusesAnotherMachine(t *testing.T) {
	server := newTestSSHD(t)

	// A syntactically valid fingerprint of some other machine.
	mapping := server.URLWithPin(t, "SHA256:"+strings.Repeat("A", 43))

	runner := pinnedRunner(t, mapping, t.TempDir())

	err := shell.Run(context.Background(), runner, "true")
	if err == nil {
		t.Fatal("a worker whose host key does not match its pin ran the command")
	}

	if !strings.Contains(err.Error(), "SHA256:") {
		t.Errorf("error = %v, want it to name the fingerprints, so an operator can see which machine answered", err)
	}
}

// TestWorkerRejectsAMalformedPin refuses at parse time rather than at dial
// time. A typo in a fingerprint that only failed on connection would look
// exactly like the machine having been replaced — which is the alarm this
// feature exists to raise, and a false one teaches operators to ignore it.
func TestWorkerRejectsAMalformedPin(t *testing.T) {
	t.Parallel()

	for _, raw := range []string{
		"ssh://box?hostkey=nonsense",
		"ssh://box?hostkey=SHA256:",
		"ssh://box?hostkey=MD5:aa:bb:cc",
	} {
		_, err := ParseWorker(raw)
		if err == nil {
			t.Errorf("ParseWorker(%q) accepted a fingerprint that can never match", raw)

			continue
		}

		if !errors.Is(err, ErrWorker) {
			t.Errorf("ParseWorker(%q) = %v, want a worker error", raw, err)
		}
	}
}

// TestWorkerPinAndKnownHostsConflict refuses naming both rather than picking
// one. They are two different answers to the same question, and an operator
// who supplied both believes something about which wins.
func TestWorkerPinAndKnownHostsConflict(t *testing.T) {
	t.Parallel()

	pin := "SHA256:" + strings.Repeat("A", 43)

	_, err := ParseWorker("ssh://box?hostkey=" + pin + "&known_hosts=/tmp/kh")
	if err == nil {
		t.Fatal("a mapping naming both a pin and a known_hosts file was accepted")
	}
}

// pinnedRunner builds a runner for a mapping that already names its own credentials.
func pinnedRunner(t *testing.T, mapping, cwd string) shell.Runner {
	t.Helper()

	runner, err := openRunner(placedSpec{RunnerSpec: shell.RunnerSpec{Cwd: cwd}, Worker: mapping})
	if err != nil {
		t.Fatalf("NewRunner: %v", err)
	}

	t.Cleanup(func() { _ = runner.Close() })

	return runner
}

// severalKeysSSHD is a stock sshd's shape: an ed25519 host key AND an ECDSA one, which x/crypto prefers, so a client that leaves the negotiation to its defaults is handed the ECDSA key whatever it was told to expect.
func severalKeysSSHD(t *testing.T) (*testSSHD, ssh.PublicKey) {
	t.Helper()

	hostSigner, hostPub, _ := testsshd.GenerateKey(t)
	_, clientPub, clientPriv := testsshd.GenerateKey(t)

	ecdsaKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatalf("generating an ECDSA host key: %v", err)
	}

	ecdsaSigner, err := ssh.NewSignerFromKey(ecdsaKey)
	if err != nil {
		t.Fatalf("building an ECDSA signer: %v", err)
	}

	config := &ssh.ServerConfig{
		PublicKeyCallback: func(_ ssh.ConnMetadata, key ssh.PublicKey) (*ssh.Permissions, error) {
			if !bytes.Equal(key.Marshal(), clientPub.Marshal()) {
				return nil, errors.New("unknown key")
			}

			return &ssh.Permissions{}, nil
		},
	}
	config.AddHostKey(hostSigner)
	config.AddHostKey(ecdsaSigner)

	server := testsshd.NewWithConfig(t, config, hostPub)

	block, err := ssh.MarshalPrivateKey(clientPriv, "")
	if err != nil {
		t.Fatalf("marshalling the client key: %v", err)
	}

	server.Identity = filepath.Join(t.TempDir(), "id_ed25519")
	mustWriteFile(t, server.Identity, pem.EncodeToMemory(block))

	return server, ecdsaSigner.PublicKey()
}

func mustWriteFile(t *testing.T, path string, content []byte) {
	t.Helper()

	err := os.WriteFile(path, content, 0o600)
	if err != nil {
		t.Fatalf("writing %s: %v", path, err)
	}
}

// A pin taken from the ed25519 key, the one ssh-keyscan and cloud consoles most often show, has to connect to a machine that also has an ECDSA key.
func TestWorkerPinOfTheEd25519KeyDialsAMachineWithSeveral(t *testing.T) {
	t.Parallel()

	server, _ := severalKeysSSHD(t)

	err := shell.Run(context.Background(), pinnedRunner(t, server.URLWithHostKeyPin(t), t.TempDir()), "true")
	if err != nil {
		t.Fatalf("a pin of the machine's own ed25519 key was refused: %v", err)
	}
}

// The other order: a pin of a key the first attempt does not ask for is still found.
func TestWorkerPinOfTheECDSAKeyDialsAMachineWithSeveral(t *testing.T) {
	t.Parallel()

	server, ecdsaPub := severalKeysSSHD(t)

	err := shell.Run(context.Background(), pinnedRunner(t, server.URLWithPin(t, ssh.FingerprintSHA256(ecdsaPub)), t.TempDir()), "true")
	if err != nil {
		t.Fatalf("a pin of the machine's own ECDSA key was refused: %v", err)
	}
}

// Walking the key types must not turn a wrong pin into anything but a mismatch: not a negotiation failure, and never a connection.
func TestWorkerWrongPinAgainstSeveralKeysIsAMismatch(t *testing.T) {
	t.Parallel()

	server, _ := severalKeysSSHD(t)

	err := shell.Run(context.Background(), pinnedRunner(t, server.URLWithPin(t, "SHA256:"+strings.Repeat("A", 43)), t.TempDir()), "true")
	if err == nil {
		t.Fatal("a machine none of whose keys match the pin ran the command")
	}

	if !strings.Contains(err.Error(), errHostKeyMismatch.Error()) || strings.Contains(err.Error(), "no common algorithm") {
		t.Errorf("error = %v, want the pin mismatch named", err)
	}
}

// A known_hosts file holding only the machine's ed25519 line, which is what a modern ssh records, has to connect to a machine that also has an ECDSA key.
func TestWorkerKnownHostsOfTheEd25519KeyDialsAMachineWithSeveral(t *testing.T) {
	t.Parallel()

	server, _ := severalKeysSSHD(t)

	host, port, err := net.SplitHostPort(server.Addr())
	if err != nil {
		t.Fatal(err)
	}

	knownHosts := filepath.Join(t.TempDir(), "known_hosts")
	mustWriteFile(t, knownHosts, []byte(knownhosts.Line([]string{"[" + host + "]:" + port}, server.HostKey)+"\n"))

	mapping := fmt.Sprintf("ssh://%s/%s?identity=%s&known_hosts=%s&ssh_config=none", server.Addr(), server.Root, server.Identity, knownHosts)

	err = shell.Run(context.Background(), pinnedRunner(t, mapping, t.TempDir()), "true")
	if err != nil {
		t.Fatalf("a known_hosts entry for the machine's ed25519 key was refused: %v", err)
	}
}
