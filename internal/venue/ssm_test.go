package venue

// The aws:// venue, against a fake control plane.
//
// The fake stands in for SSM itself: SendCommand runs the install script's
// effects on this machine, and the forwarded session is a real TCP connection
// to a real sshd. So everything except AWS is real, and what is faked is
// exactly the part that needs an AWS account.
//
// The data channel is seamed out rather than faked here: it has its own tests
// one package over, against an agent that speaks the real protocol, and
// running it twice would test the fake rather than the venue.

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	ec2types "github.com/aws/aws-sdk-go-v2/service/ec2/types"
	"github.com/aws/aws-sdk-go-v2/service/ssm"
	ssmtypes "github.com/aws/aws-sdk-go-v2/service/ssm/types"
	"golang.org/x/crypto/ssh"

	"github.com/jtarchie/steps/internal/shell"
	"github.com/jtarchie/steps/internal/testsshd"
	"github.com/jtarchie/steps/internal/venue/ssmdial"
)

// fakeSSM is the control plane: it runs bootstrap scripts locally and
// forwards sessions to whatever port they reported.
type fakeSSM struct {
	t *testing.T

	// platform is what DescribeInstanceInformation reports.
	platform ssmtypes.PlatformType
	// unmanaged makes DescribeInstanceInformation report nothing, the shape
	// of an instance SSM cannot reach.
	unmanaged bool
	// unmanagedBefore is how many answers report nothing before the agent
	// registers — a freshly launched instance takes 1-3 minutes to appear.
	unmanagedBefore int
	// lostBefore is how many answers carry a record whose agent is
	// ConnectionLost before it comes back Online. The shape of a PARKED
	// instance that was just started again: SSM keeps the registration while
	// the machine is stopped, so the record is there the whole time the agent
	// is reconnecting, and only the ping says so.
	lostBefore int

	// answer stands in for running a script, for a fake whose "instance" is a test sshd rather than this machine.
	answer func(script string) string

	mu        sync.Mutex
	described int
	scripts   []string
	output    string
	failed    bool
	commands  int
}

func (f *fakeSSM) DescribeInstanceInformation(
	_ context.Context, _ *ssm.DescribeInstanceInformationInput, _ ...func(*ssm.Options),
) (*ssm.DescribeInstanceInformationOutput, error) {
	f.mu.Lock()
	f.described++
	described := f.described
	f.mu.Unlock()

	if f.unmanaged || described <= f.unmanagedBefore {
		return &ssm.DescribeInstanceInformationOutput{}, nil
	}

	platform := f.platform
	if platform == "" {
		platform = ssmtypes.PlatformTypeLinux
	}

	ping := ssmtypes.PingStatusOnline
	if described <= f.unmanagedBefore+f.lostBefore {
		ping = ssmtypes.PingStatusConnectionLost
	}

	return &ssm.DescribeInstanceInformationOutput{
		InstanceInformationList: []ssmtypes.InstanceInformation{
			{PlatformType: platform, PingStatus: ping},
		},
	}, nil
}

// SendCommand runs the bootstrap for real, with sh, on this machine. That is
// the point: the script is the part of this feature most likely to be wrong,
// and a fake that only pretended to run it would prove nothing.
func (f *fakeSSM) SendCommand(
	ctx context.Context, in *ssm.SendCommandInput, _ ...func(*ssm.Options),
) (*ssm.SendCommandOutput, error) {
	script := in.Parameters["commands"][0]

	f.mu.Lock()
	f.scripts = append(f.scripts, script)
	f.commands++
	f.mu.Unlock()

	if f.answer != nil {
		f.mu.Lock()
		f.output = f.answer(script)
		f.mu.Unlock()

		return &ssm.SendCommandOutput{Command: &ssmtypes.Command{CommandId: aws.String("c-1")}}, nil
	}

	out, err := exec.CommandContext(ctx, "sh", "-c", script).CombinedOutput() //nolint:gosec // the script under test

	f.mu.Lock()
	f.output = string(out)
	f.failed = err != nil
	f.mu.Unlock()

	return &ssm.SendCommandOutput{Command: &ssmtypes.Command{CommandId: aws.String("c-1")}}, nil
}

func (f *fakeSSM) GetCommandInvocation(
	_ context.Context, _ *ssm.GetCommandInvocationInput, _ ...func(*ssm.Options),
) (*ssm.GetCommandInvocationOutput, error) {
	f.mu.Lock()
	defer f.mu.Unlock()

	status := ssmtypes.CommandInvocationStatusSuccess
	if f.failed {
		status = ssmtypes.CommandInvocationStatusFailed
	}

	return &ssm.GetCommandInvocationOutput{
		Status:                status,
		StandardOutputContent: aws.String(f.output),
		StandardErrorContent:  aws.String(f.output),
	}, nil
}

// StartSession is never reached: these tests seam ssmForward instead, so the
// forwarded session is a plain TCP dial to the port the bootstrap reported.
// The data channel that would carry it has its own tests one package over,
// against a fake agent that speaks the real protocol.
func (f *fakeSSM) StartSession(
	_ context.Context, _ *ssm.StartSessionInput, _ ...func(*ssm.Options),
) (*ssm.StartSessionOutput, error) {
	return nil, errNotForwardedHere
}

func (f *fakeSSM) TerminateSession(
	_ context.Context, _ *ssm.TerminateSessionInput, _ ...func(*ssm.Options),
) (*ssm.TerminateSessionOutput, error) {
	return nil, errNotForwardedHere
}

// errNotForwardedHere marks the seam these tests deliberately do not cross.
var errNotForwardedHere = errors.New("StartSession is seamed out in venue tests; see ssmForward")

// localSSMWorker is an aws:// step whose "instance" is a test sshd in front of this machine's docker daemon: SSM's control plane and tunnel are faked, the ssh and the engine API are real.
func localSSMWorker(t *testing.T, fake *fakeSSM, cwd string, outputs ...string) placedSpec {
	t.Helper()

	socket := hostDockerSocket(t)
	seamSSMToSSHD(t, fake, newSSMSSHD(t, fake))
	seamCloudSocket(t, socket)
	// A wait SSM ends asks EC2 after the instance (#351), which must never be the real one.
	describedAWSWorker(t, describedEC2{state: ec2types.InstanceStateNameRunning})

	return placedSpec{RunnerSpec: shell.RunnerSpec{
		Cwd:   cwd,
		Image: "alpine:3",
		Fetch: outputs}, Worker: "aws://i-0abc123def456789"}
}

func seamCloudSocket(t *testing.T, socket string) {
	t.Helper()

	previous := cloudDockerSocket
	cloudDockerSocket = socket

	t.Cleanup(func() { cloudDockerSocket = previous })
}

// newSSMSSHD accepts the steps user with exactly a key some SendCommand installed, which is what proves the install carried the key the dial then uses.
func newSSMSSHD(t *testing.T, fake *fakeSSM) *testSSHD {
	t.Helper()

	hostSigner, hostPub, _ := generateKey(t)

	config := &ssh.ServerConfig{
		PublicKeyCallback: func(meta ssh.ConnMetadata, key ssh.PublicKey) (*ssh.Permissions, error) {
			line := strings.TrimSpace(string(ssh.MarshalAuthorizedKey(key)))

			fake.mu.Lock()
			defer fake.mu.Unlock()

			for _, script := range fake.scripts {
				if meta.User() == awsSSHUser && strings.Contains(script, line) {
					return &ssh.Permissions{}, nil
				}
			}

			return nil, errors.New("no install carried this key")
		},
	}
	config.AddHostKey(hostSigner)
	// A second host key of a type the client prefers, as a real sshd offers several: the install reports ed25519, and the dial must not negotiate the other.
	addECDSAHostKey(t, config)

	server := testsshd.NewWithConfig(t, config, hostPub)

	fake.answer = func(string) string {
		return awsHostKeyMarker + strings.TrimSpace(string(ssh.MarshalAuthorizedKey(hostPub))) + "\n"
	}

	return server
}

func seamSSMToSSHD(t *testing.T, fake *fakeSSM, server *testSSHD) {
	t.Helper()

	fake.t = t

	previousAPI, previousForward := ssmAPIFor, ssmForward

	// A fresh install per test: the cache is keyed by instance id, which every test here shares.
	awsInstalled.Clear()

	ssmAPIFor = func(context.Context, Worker) (ssmdial.API, error) { return fake, nil }
	ssmForward = func(ctx context.Context, _ ssmdial.API, _ string, port int) (io.ReadWriteCloser, error) {
		if port != 22 {
			return nil, fmt.Errorf("forwarded to port %d; a docker+ worker is reached through sshd on 22", port)
		}

		conn, err := (&net.Dialer{}).DialContext(ctx, "tcp", server.Addr())
		if err != nil {
			return nil, fmt.Errorf("reaching the test sshd: %w", err)
		}

		return conn, nil
	}

	t.Cleanup(func() {
		ssmAPIFor, ssmForward = previousAPI, previousForward
		awsInstalled.Clear()
	})
}

// TestVenueRunsAStepOnAnSSMWorker is the feature: a step placed on an aws://
// worker is bootstrapped through the control plane, reached over a forwarded
// session, and gives its outputs back — the same contract every other venue
// meets, over a transport with no inbound port.
func TestVenueRunsAStepOnAnSSMWorker(t *testing.T) {
	fake := &fakeSSM{}

	cwd := t.TempDir()
	mustWrite(t, filepath.Join(cwd, "data", "seed.txt"), "seed\n")
	mustMkdir(t, filepath.Join(cwd, "out"))

	runner := newLocalRunner(t, localSSMWorker(t, fake, cwd, "out"))

	err := shell.Run(context.Background(), runner, "cat data/seed.txt > out/report.txt")
	if err != nil {
		t.Fatalf("Run on an aws:// worker: %v", err)
	}

	got := mustRead(t, filepath.Join(cwd, "out", "report.txt"))
	if got != "seed\n" {
		t.Errorf("out/report.txt = %q, want %q", got, "seed\n")
	}

	fake.mu.Lock()
	defer fake.mu.Unlock()

	if fake.commands != 1 {
		t.Errorf("the venue sent %d install commands, want 1 for one session", fake.commands)
	}

	if !strings.Contains(fake.scripts[0], "restrict,port-forwarding") || !strings.Contains(fake.scripts[0], "expiry-time") {
		t.Errorf("the installed key is not restricted to forwarding and set to expire:\n%s", fake.scripts[0])
	}
}

// The install costs a SendCommand, seconds each; a second step on the same instance must not pay it again.
func TestSSMWorkerInstallsItsKeyOncePerInstance(t *testing.T) {
	fake := &fakeSSM{}
	spec := localSSMWorker(t, fake, t.TempDir())

	for range 2 {
		runner := newLocalRunner(t, spec)

		err := shell.Run(context.Background(), runner, "true")
		if err != nil {
			t.Fatal(err)
		}

		_ = runner.Close()
	}

	fake.mu.Lock()
	defer fake.mu.Unlock()

	if fake.commands != 1 {
		t.Errorf("two sessions sent %d install commands, want 1", fake.commands)
	}
}

// TestVenueRefusesAWindowsSSMWorker pins that the refusal happens BEFORE a
// binary is fetched or a process started on someone's instance, even though
// the handshake would catch it either way.
func TestVenueRefusesAWindowsSSMWorker(t *testing.T) {
	fake := &fakeSSM{platform: ssmtypes.PlatformTypeWindows}

	runner := newLocalRunner(t, localSSMWorker(t, fake, t.TempDir()))

	err := shell.Run(context.Background(), runner, "true")
	if err == nil {
		t.Fatal("a Windows instance was accepted")
	}

	if !strings.Contains(err.Error(), "Windows") {
		t.Errorf("error = %v, want it to name Windows", err)
	}

	fake.mu.Lock()
	defer fake.mu.Unlock()

	if fake.commands != 0 {
		t.Errorf("%d commands ran on a worker that was going to be refused", fake.commands)
	}
}

// TestVenueReportsAnInstanceSSMCannotReach pins the error an operator most
// often hits first: the instance profile is missing, so SSM has never heard
// of the machine.
func TestVenueReportsAnInstanceSSMCannotReach(t *testing.T) {
	shrinkRegisterWait(t)

	fake := &fakeSSM{unmanaged: true}

	runner := newLocalRunner(t, localSSMWorker(t, fake, t.TempDir()))

	err := shell.Run(context.Background(), runner, "true")
	if err == nil {
		t.Fatal("an unmanaged instance was accepted")
	}

	if !strings.Contains(err.Error(), "AmazonSSMManagedInstanceCore") {
		t.Errorf("error = %v, want the error to name what is missing", err)
	}
}

// TestParseAWSWorker pins the mapping grammar: what names an instance, and
// what can never work and is therefore refused when read.
func TestParseAWSWorker(t *testing.T) {
	t.Parallel()

	worker, err := ParseWorker("aws://i-0abc123def456789?region=us-west-2")
	if err != nil {
		t.Fatalf("ParseWorker: %v", err)
	}

	if worker.Instance != "i-0abc123def456789" || worker.Region != "us-west-2" {
		t.Errorf("parsed = %+v, want the instance and region", worker)
	}

	if got := worker.Address(); got != "aws://i-0abc123def456789" {
		t.Errorf("Address() = %q, want the instance without the options", got)
	}

	for _, raw := range []string{
		"aws://not-an-instance",
		"aws://",
		"aws://i-0abc123def456789/mnt/fast",
		"aws://stopped/i-0abc123def456789/mnt/fast",
		"aws://launch/lt-0def4567890abcde/mnt/fast",
		"aws://i-0abc123def456789?shim=/usr/local/bin/steps",
	} {
		_, err = ParseWorker(raw)
		if !errors.Is(err, ErrWorker) {
			t.Errorf("ParseWorker(%q) = %v, want ErrWorker", raw, err)
		}
	}
}

// shrinkRegisterWait makes the agent-registration wait testable.
//
// The real bound is minutes, because that is how long amazon-ssm-agent takes
// to register a freshly launched instance. The branch worth proving is that
// the dial retries at all, not how long it is willing to.
func shrinkRegisterWait(t *testing.T) {
	t.Helper()

	previousTimeout, previousPoll := registerTimeout, registerPoll
	registerTimeout, registerPoll = 2*time.Second, 5*time.Millisecond

	t.Cleanup(func() { registerTimeout, registerPoll = previousTimeout, previousPoll })
}

// TestDialWaitsForTheSSMAgentToRegister pins the other half of what a real
// launch caught: an instance EC2 calls "running" has no SSM agent registered
// for another one to three minutes, and asking once fails every time.
//
// The comment on waitForRunning promised this wait — "the dial that follows
// waits for the agent on its own terms" — and nothing implemented it, so the
// launch rung could not have worked even once EC2 admitted the instance
// existed.
func TestDialWaitsForTheSSMAgentToRegister(t *testing.T) {
	shrinkRegisterWait(t)

	cwd := t.TempDir()
	mustWrite(t, filepath.Join(cwd, "data", "seed.txt"), "seed\n")

	fake := &fakeSSM{unmanagedBefore: 2}
	runner := newLocalRunner(t, localSSMWorker(t, fake, cwd))

	err := shell.Run(context.Background(), runner, "true")
	if err != nil {
		t.Fatalf("Run: %v", err)
	}

	fake.mu.Lock()
	defer fake.mu.Unlock()

	if fake.described < 3 {
		t.Errorf("described = %d, want the unregistered answers to have been retried", fake.described)
	}
}

// TestDialWaitsForAReconnectingSSMAgent pins the half of the register wait
// that presence alone cannot see.
//
// SSM keeps an instance's registration for weeks after its agent stops
// answering, so a PARKED machine that was just started again has a record the
// whole time the agent is reconnecting. Reading the record as reachability
// made the wait a no-op on exactly the rung whose reconnect it was built for —
// waitForRunning returns the moment EC2 says "running", and the SendCommand
// that follows is answered with InvalidInstanceId, which is fatal.
func TestDialWaitsForAReconnectingSSMAgent(t *testing.T) {
	shrinkRegisterWait(t)

	cwd := t.TempDir()
	mustWrite(t, filepath.Join(cwd, "data", "seed.txt"), "seed\n")

	fake := &fakeSSM{lostBefore: 2}
	runner := newLocalRunner(t, localSSMWorker(t, fake, cwd))

	err := shell.Run(context.Background(), runner, "true")
	if err != nil {
		t.Fatalf("Run: %v", err)
	}

	fake.mu.Lock()
	defer fake.mu.Unlock()

	if fake.described < 3 {
		t.Errorf("described = %d, want the ConnectionLost answers to have been polled through", fake.described)
	}
}

// A cached host key that no longer matches (a root volume replaced under the same instance id) is one reinstall, never a dial that fails for the life of the process.
func TestSSMWorkerReinstallsPastAStaleHostKey(t *testing.T) {
	fake := &fakeSSM{}
	spec := localSSMWorker(t, fake, t.TempDir())

	_, stale, _ := generateKey(t)
	awsInstalled.Store("i-0abc123def456789", stale)

	runner := newLocalRunner(t, spec)

	err := shell.Run(context.Background(), runner, "true")
	if err != nil {
		t.Fatalf("Run past a stale host key: %v", err)
	}

	fake.mu.Lock()
	defer fake.mu.Unlock()

	if fake.commands != 1 {
		t.Errorf("sent %d installs, want exactly one after the mismatch", fake.commands)
	}
}
