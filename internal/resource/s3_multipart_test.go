package resource

import (
	"bytes"
	"context"
	"crypto/rand"
	"fmt"
	"io"
	"maps"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/jtarchie/steps/internal/config"
	"github.com/jtarchie/steps/internal/shell"
)

// minioSecrets is the login of the MinIO startMinio starts, as the resource's secrets.
var minioSecrets = map[string]string{"MINIO_KEY": "steps-test", "MINIO_SECRET": "steps-test-secret"} //nolint:gochecknoglobals,gosec // a test MinIO's login, read-only

// startMinio serves a fresh MinIO on loopback and answers a client for bucket on it, the bucket made. Skipped where no minio binary is on PATH.
func startMinio(t *testing.T, bucket string) *s3Client {
	t.Helper()

	binary, err := exec.LookPath("minio")
	if err != nil {
		t.Skip("minio is not on PATH")
	}

	listener, err := (&net.ListenConfig{}).Listen(t.Context(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Skipf("cannot listen: %v", err)
	}

	addr := listener.Addr().String()
	_ = listener.Close()

	ctx, cancel := context.WithCancel(context.Background())
	server := exec.CommandContext(ctx, binary, "server", "--quiet", "--address", addr, t.TempDir()) //nolint:gosec // the binary on PATH, args this test chose
	server.Env = append(os.Environ(), "MINIO_ROOT_USER=steps-test", "MINIO_ROOT_PASSWORD=steps-test-secret", "MINIO_BROWSER=off")

	err = server.Start()
	if err != nil {
		cancel()
		t.Fatalf("starting minio: %v", err)
	}

	t.Cleanup(func() {
		cancel()
		_ = server.Wait()
	})

	client, err := newS3Client(shell.WithSecretEnv(t.Context(), minioSecrets), config.S3Source{Bucket: bucket, Endpoint: "http://" + addr, UsePathStyle: true, AccessKeyIDEnv: "MINIO_KEY", SecretAccessKeyEnv: "MINIO_SECRET"})
	if err != nil {
		t.Fatal(err)
	}

	t.Cleanup(client.close)

	// Health first, each probe short, so one stalled request cannot spend the whole wait; then the bucket, once.
	probe := &http.Client{Timeout: 2 * time.Second, Transport: &http.Transport{}}
	defer probe.CloseIdleConnections()

	deadline := time.Now().Add(30 * time.Second)

	for {
		request, _ := http.NewRequestWithContext(t.Context(), http.MethodGet, "http://"+addr+"/minio/health/cluster", nil)

		response, err := probe.Do(request)
		if err == nil {
			_ = response.Body.Close()

			if response.StatusCode == http.StatusOK {
				break
			}
		}

		if time.Now().After(deadline) {
			t.Fatalf("minio never became healthy: %v", err)
		}

		time.Sleep(50 * time.Millisecond)
	}

	_, _, err = client.send(t.Context(), http.MethodPut, client.bucketURL(), nil, nil)
	if err != nil {
		t.Fatalf("making bucket %s: %v", bucket, err)
	}

	return client
}

// TestS3PutOverTheLimitGoesUpInParts crosses the seam multipart adds: the parts are signed here and sent by curl on this machine, the upload is opened and completed here, and MinIO, which refuses a bad signature or a part under 5 MiB, ends up holding the file's bytes as one object made of parts.
func TestS3PutOverTheLimitGoesUpInParts(t *testing.T) {
	t.Parallel()

	client := startMinio(t, "releases")
	source := client.source

	payload := make([]byte, 12<<20+12345)
	_, _ = rand.Read(payload)

	dir := t.TempDir()

	err := os.MkdirAll(filepath.Join(dir, "out"), 0o750)
	if err == nil {
		err = os.WriteFile(filepath.Join(dir, "out", "app-1.0.0.bin"), payload, 0o600)
	}

	if err != nil {
		t.Fatal(err)
	}

	resource := config.Resource{Name: "r", Source: map[string]any{
		"bucket": source.Bucket, "endpoint": source.Endpoint, "use_path_style": true, "regexp": "builds/app-(.*).bin",
		"access_key_id_env": source.AccessKeyIDEnv, "secret_access_key_env": source.SecretAccessKeyEnv,
	}}

	backend := s3Backend{singlePutMax: 8 << 20, partSize: 5 << 20}

	version, err := backend.out(shell.WithSecretEnv(t.Context(), minioSecrets), Call{Resource: resource, Params: map[string]any{"file": "out/app-*.bin", "content_type": "application/x-test"}, Dir: dir})
	if err != nil {
		t.Fatalf("out: %v", err)
	}

	if version[s3PathField] != "builds/app-1.0.0.bin" {
		t.Errorf("out = %v, want the uploaded key", version)
	}

	got, header, err := client.send(t.Context(), http.MethodGet, client.objectURL("builds/app-1.0.0.bin"), nil, nil)
	if err != nil {
		t.Fatal(err)
	}

	if !bytes.Equal(got, payload) {
		t.Errorf("the bucket holds %d bytes, want the %d uploaded, unchanged", len(got), len(payload))
	}

	// An object assembled from parts has an ETag ending in -<parts>: 5 MiB, 5 MiB and the rest.
	if etag := header.Get("ETag"); !strings.HasSuffix(strings.Trim(etag, `"`), "-3") {
		t.Errorf("ETag %s, want an object of 3 parts", etag)
	}

	if contentType := header.Get("Content-Type"); contentType != "application/x-test" {
		t.Errorf("Content-Type %q, want params.content_type", contentType)
	}

	if open := openUploads(t, client); open != "" {
		t.Errorf("an upload was left open: %s", open)
	}
}

// openUploads is the multipart uploads the bucket still holds open.
func openUploads(t *testing.T, client *s3Client) string {
	t.Helper()

	uploads := client.bucketURL()
	uploads.RawQuery = "uploads"

	listing, _, err := client.send(t.Context(), http.MethodGet, uploads, nil, nil)
	if err != nil {
		t.Fatal(err)
	}

	if strings.Contains(string(listing), "<UploadId>") {
		return string(listing)
	}

	return ""
}

// putTree lays out files under dir, by path.
func putTree(t *testing.T, files map[string][]byte) string {
	t.Helper()

	dir := t.TempDir()

	for name, body := range files {
		err := os.MkdirAll(filepath.Dir(filepath.Join(dir, name)), 0o750)
		if err == nil {
			err = os.WriteFile(filepath.Join(dir, name), body, 0o600)
		}

		if err != nil {
			t.Fatal(err)
		}
	}

	return dir
}

func minioResource(client *s3Client, mode map[string]any) config.Resource {
	source := map[string]any{
		"bucket": client.source.Bucket, "endpoint": client.source.Endpoint, "use_path_style": true,
		"access_key_id_env": client.source.AccessKeyIDEnv, "secret_access_key_env": client.source.SecretAccessKeyEnv,
	}
	maps.Copy(source, mode)

	return config.Resource{Name: "r", Source: source}
}

// TestS3VersionedPartsRecordTheVersion: a versioned_file put in parts records the version id the complete call answered.
func TestS3VersionedPartsRecordTheVersion(t *testing.T) {
	t.Parallel()

	client := startMinio(t, "config")

	_, _, err := client.send(t.Context(), http.MethodPut, client.uploadURL("", url.Values{"versioning": {""}}), nil, []byte(`<VersioningConfiguration xmlns="http://s3.amazonaws.com/doc/2006-03-01/"><Status>Enabled</Status></VersioningConfiguration>`))
	if err != nil {
		t.Fatal(err)
	}

	big := make([]byte, 6<<20)
	_, _ = rand.Read(big)

	ctx := shell.WithSecretEnv(t.Context(), minioSecrets)
	backend := s3Backend{singlePutMax: 1 << 20, partSize: 5 << 20}

	version, err := backend.out(ctx, Call{Resource: minioResource(client, map[string]any{"versioned_file": "prod/big.bin"}), Params: map[string]any{"file": "out/big.bin"}, Dir: putTree(t, map[string][]byte{"out/big.bin": big})})
	if err != nil {
		t.Fatalf("versioned out: %v", err)
	}

	ids, err := client.versions(t.Context(), "prod/big.bin")
	if err != nil || len(ids) != 1 || version[s3VersionIDField] != ids[0] {
		t.Errorf("recorded %v; the bucket holds versions %v, %v", version, ids, err)
	}
}

// TestS3FolderSendsItsLargeFileInParts: a folder put sends a file over the limit in parts of its own, beside the small ones it batches.
func TestS3FolderSendsItsLargeFileInParts(t *testing.T) {
	t.Parallel()

	client := startMinio(t, "drops")

	big := make([]byte, 6<<20)
	_, _ = rand.Read(big)

	_, err := s3Backend{singlePutMax: 1 << 20, partSize: 5 << 20}.out(shell.WithSecretEnv(t.Context(), minioSecrets), Call{Resource: minioResource(client, map[string]any{"prefix": "drop/"}), Params: map[string]any{"dir": "out"}, Dir: putTree(t, map[string][]byte{"out/a.txt": []byte("a"), "out/sub/big.bin": big, "out/z.txt": []byte("z")})})
	if err != nil {
		t.Fatalf("folder out: %v", err)
	}

	for key, want := range map[string][]byte{"drop/a.txt": []byte("a"), "drop/sub/big.bin": big, "drop/z.txt": []byte("z")} {
		got, header, err := client.send(t.Context(), http.MethodGet, client.objectURL(key), nil, nil)
		if err != nil || !bytes.Equal(got, want) {
			t.Errorf("%s holds %d bytes, %v; want %d", key, len(got), err, len(want))
		}

		if multipart := strings.Contains(header.Get("ETag"), "-"); multipart != (len(want) > 1<<20) {
			t.Errorf("%s has ETag %s; want parts only for the file over the limit", key, header.Get("ETag"))
		}
	}
}

// TestS3FailedPartsAreGivenBack: a multipart put that fails gives its upload back, so no parts are left billed in the bucket, both when the bucket refuses to join the parts and when the put's own context is cancelled as it fails.
func TestS3FailedPartsAreGivenBack(t *testing.T) {
	t.Parallel()

	client := startMinio(t, "releases")
	payload := make([]byte, 3<<20)
	resource := minioResource(client, map[string]any{"regexp": "builds/app-(.*).bin"})

	// Parts under 5 MiB that are not the last are refused when the upload is completed.
	_, err := s3Backend{singlePutMax: 1 << 20, partSize: 1 << 20}.out(shell.WithSecretEnv(t.Context(), minioSecrets), Call{Resource: resource, Params: map[string]any{"file": "out/app-*.bin"}, Dir: putTree(t, map[string][]byte{"out/app-1.0.0.bin": payload})})
	if err == nil || !strings.Contains(err.Error(), "EntityTooSmall") {
		t.Errorf("out = %v, want the bucket's refusal to join parts under 5 MiB", err)
	}

	if open := openUploads(t, client); open != "" {
		t.Errorf("a refused upload was left open: %s", open)
	}

	ctx, cancel := context.WithCancel(shell.WithSecretEnv(t.Context(), minioSecrets))
	defer cancel()

	ctx = WithHere(ctx, func(context.Context, shell.RunnerSpec) (shell.Runner, error) {
		return cancellingRunner{cancel: cancel}, nil
	})

	_, err = s3Backend{singlePutMax: 1 << 20}.out(ctx, Call{Resource: resource, Params: map[string]any{"file": "out/app-*.bin"}, Dir: t.TempDir()})
	if err == nil {
		t.Error("out succeeded; want the cancelled part upload to fail it")
	}

	if open := openUploads(t, client); open != "" {
		t.Errorf("an upload whose put was cancelled was left open: %s", open)
	}
}

// cancellingRunner answers the match as a 3 MiB file, then cancels the put and fails as its parts go up.
type cancellingRunner struct{ cancel context.CancelFunc }

func (r cancellingRunner) Exec(_ context.Context, command shell.Command) (shell.Result, error) {
	if strings.Contains(command.Script, "wc -c") {
		return shell.Result{Stdout: "out/app-1.0.0.bin\n3145728\n"}, nil
	}

	r.cancel()

	return shell.Result{}, context.Canceled
}

func (r cancellingRunner) WithLabel(string) shell.Runner { return r }
func (cancellingRunner) Close() error                    { return nil }

// TestS3SendRefusesAnErrorAnsweredOK: S3 can answer a CompleteMultipartUpload with 200 and an <Error> body, which is a failure, not a finished object.
func TestS3SendRefusesAnErrorAnsweredOK(t *testing.T) {
	t.Parallel()

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`<?xml version="1.0" encoding="UTF-8"?><Error><Code>InternalError</Code><Message>try again</Message></Error>`))
	}))
	t.Cleanup(server.Close)

	client := &s3Client{source: config.S3Source{Bucket: "b", Endpoint: server.URL, UsePathStyle: true}, http: server.Client()}

	_, err := client.completeUpload(t.Context(), "k", "id", []string{`"e1"`})
	if err == nil || !strings.Contains(err.Error(), "InternalError") {
		t.Errorf("complete = %v, want the error the 200 carried", err)
	}
}

// TestS3PartETagsAreReadInOrder: each part's ETag is the one printed after its own marker, and an answer that skips a part or leaves one without an ETag is refused rather than completed wrong.
func TestS3PartETagsAreReadInOrder(t *testing.T) {
	t.Parallel()

	got, err := s3PartETags([]string{`"e1"`}, "part 2\r\nHTTP/1.1 200 OK\r\nETag: \"e2\"\r\n\r\npart 3\r\netag: \"e3\"\r\n")
	if err != nil || !reflect.DeepEqual(got, []string{`"e1"`, `"e2"`, `"e3"`}) {
		t.Errorf("s3PartETags = %v, %v", got, err)
	}

	for answer, want := range map[string]string{
		"part 3\nETag: \"e\"\n":                    "part 3 where part 2",
		"part 2\nETag: \"e\"\npart 3\nServer: x\n": "no ETag for it",
	} {
		_, err := s3PartETags([]string{`"e1"`}, answer)
		if err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("s3PartETags(%q) = %v, want %q", answer, err, want)
		}
	}
}

// TestS3PartsAllSentOrNoneCompleted: a parts batch whose last part the transfer never reached fails the put rather than completing a shorter object.
func TestS3PartsAllSentOrNoneCompleted(t *testing.T) {
	t.Parallel()

	client := startMinio(t, "releases")

	var envs []map[string]string

	ctx := WithHere(shell.WithSecretEnv(t.Context(), minioSecrets), func(context.Context, shell.RunnerSpec) (shell.Runner, error) {
		return recordingRunner{answers: []string{"out/app-1.0.0.bin\n3145728\n", "part 1\nETag: \"e1\"\npart 2\nETag: \"e2\"\n"}, envs: &envs}, nil
	})

	_, err := s3Backend{singlePutMax: 1 << 20, partSize: 1 << 20}.out(ctx, Call{Resource: minioResource(client, map[string]any{"regexp": "builds/app-(.*).bin"}), Params: map[string]any{"file": "out/app-*.bin"}, Dir: t.TempDir()})
	if err == nil || !strings.Contains(err.Error(), "2 of its 3 parts") {
		t.Errorf("out = %v, want the missing part named", err)
	}

	if open := openUploads(t, client); open != "" {
		t.Errorf("an upload with a part missing was left open: %s", open)
	}
}

// partsRunner answers the match as a file of size bytes, and each parts batch with an ETag per part it was handed, recording every command's environment.
type partsRunner struct {
	size int64
	envs *[]map[string]string
}

func (r partsRunner) Exec(ctx context.Context, command shell.Command) (shell.Result, error) {
	env := shell.SecretEnv(ctx)
	*r.envs = append(*r.envs, env)

	if strings.Contains(command.Script, "wc -c") {
		return shell.Result{Stdout: "out/app-1.0.0.bin\n" + strconv.FormatInt(r.size, 10) + "\n"}, nil
	}

	var answer strings.Builder

	for line := range strings.Lines(env[s3EnvConfig]) {
		n, _, _ := strings.Cut(line, "\t")
		fmt.Fprintf(&answer, "part %s\r\nHTTP/1.1 200 OK\r\nETag: \"e%s\"\r\n\r\n", n, n)
	}

	return shell.Result{Stdout: answer.String()}, nil
}

func (r partsRunner) WithLabel(string) shell.Runner { return r }
func (partsRunner) Close() error                    { return nil }

// TestS3ManyPartsGoUpInBatches: a file of hundreds of parts is signed and sent a bounded batch at a time, each part's range cut where it belongs, never with the keys, and completed with every part once, in order.
func TestS3ManyPartsGoUpInBatches(t *testing.T) {
	t.Parallel()

	const parts = 300

	var completed []byte

	server := httptest.NewServer(uploadBucket(&completed))
	t.Cleanup(server.Close)

	var envs []map[string]string

	ctx := shell.WithSecretEnv(t.Context(), map[string]string{"K": "AKIDEXAMPLE", "S": "the-secret-access-key"})
	ctx = WithHere(ctx, func(context.Context, shell.RunnerSpec) (shell.Runner, error) {
		return partsRunner{size: parts<<20 - 7, envs: &envs}, nil
	})

	resource := config.Resource{Name: "r", Source: map[string]any{"bucket": "b", "endpoint": server.URL, "use_path_style": true, "regexp": "builds/app-(.*).bin", "access_key_id_env": "K", "secret_access_key_env": "S"}}

	_, err := s3Backend{singlePutMax: 1 << 20, partSize: 1 << 20}.out(ctx, Call{Resource: resource, Params: map[string]any{"file": "out/app-*.bin"}, Dir: t.TempDir()})
	if err != nil {
		t.Fatalf("out: %v", err)
	}

	assertNoKeys(t, envs, "AKIDEXAMPLE", "the-secret-access-key")

	assertPartBatches(t, envs[1:])

	var want strings.Builder
	for n := 1; n <= parts; n++ {
		fmt.Fprintf(&want, "<Part><PartNumber>%d</PartNumber><ETag>&#34;e%d&#34;</ETag></Part>", n, n)
	}

	if !strings.Contains(string(completed), "<CompleteMultipartUpload>"+want.String()+"</CompleteMultipartUpload>") {
		t.Errorf("completed with %.300s..., want parts 1 to %d once each, in order", completed, parts)
	}
}

// uploadBucket answers opening upload up-1 and completing it, keeping the complete call's body in completed.
func uploadBucket(completed *[]byte) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Query().Has("uploads"):
			_, _ = w.Write([]byte(`<InitiateMultipartUploadResult><UploadId>up-1</UploadId></InitiateMultipartUploadResult>`))
		case r.URL.Query().Get("uploadId") == "up-1" && r.Method == http.MethodPost:
			*completed, _ = io.ReadAll(r.Body)
			_, _ = w.Write([]byte(`<CompleteMultipartUploadResult><Key>k</Key></CompleteMultipartUploadResult>`))
		default:
			http.Error(w, "unexpected "+r.Method+" "+r.URL.String(), http.StatusBadRequest)
		}
	}
}

// assertPartBatches checks the parts batches went up several bounded batches, each part's line naming its number and the MiB it starts at.
func assertPartBatches(t *testing.T, batches []map[string]string) {
	t.Helper()

	if len(batches) < 3 {
		t.Errorf("sent the parts in %d command(s), want several bounded batches", len(batches))
	}

	sent := 0

	for i, env := range batches {
		if len(env[s3EnvConfig]) > s3BatchBytes+2048 {
			t.Errorf("batch %d was handed %d bytes of links, want about %d at most", i, len(env[s3EnvConfig]), s3BatchBytes)
		}

		for line := range strings.Lines(env[s3EnvConfig]) {
			sent++

			if want := fmt.Sprintf("%d\t%d\t1\t", sent, sent-1); !strings.HasPrefix(line, want) || !strings.Contains(line, "partNumber="+strconv.Itoa(sent)+"&") {
				t.Fatalf("part line %.120q, want part %d cut at MiB %d", line, sent, sent-1)
			}
		}
	}
}

// TestS3PartsScriptReadsALastLineWithNoBreak runs the parts script with this machine's tools on a batch whose last line lost its line break, as a transport that trims a variable would leave it: every part is still sent.
func TestS3PartsScriptReadsALastLineWithNoBreak(t *testing.T) {
	t.Parallel()

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("ETag", `"`+r.URL.Query().Get("partNumber")+`"`)
	}))
	t.Cleanup(server.Close)

	dir := putTree(t, map[string][]byte{"big.bin": make([]byte, 3<<20)})

	command := exec.CommandContext(t.Context(), "sh", "-c", s3PartsScript)
	command.Dir = dir
	command.Env = append(os.Environ(), s3EnvFile+"=big.bin", s3EnvConfig+"=1\t0\t2\t"+server.URL+"/?partNumber=1\n2\t2\t2\t"+server.URL+"/?partNumber=2")

	out, err := command.Output()
	if err != nil {
		t.Fatalf("parts script: %v", err)
	}

	etags, err := s3PartETags(nil, string(out))
	if err != nil || !reflect.DeepEqual(etags, []string{`"1"`, `"2"`}) {
		t.Errorf("the script answered %v, %v from %q; want both parts", etags, err, out)
	}
}
