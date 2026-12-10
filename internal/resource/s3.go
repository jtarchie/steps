package resource

// The built-in s3 type. A check lists the bucket from this process, which is the only part that needs the keys. A get or put signs a URL for the one object and runs curl against it through the stage's runner, so on a worker the bytes go bucket to worker and the keys stay here.

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"path"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/jtarchie/steps/internal/config"
	"github.com/jtarchie/steps/internal/events"
	"github.com/jtarchie/steps/internal/shell"
)

const (
	s3PathField      = "path"
	s3VersionIDField = "version_id"
	s3PrefixField    = "prefix"
	s3FilesField     = "files"

	// One curl is handed about this much config, which rides in one environment variable: Linux caps a variable at 128 KiB, and an ssh worker takes the whole environment in one request.
	s3BatchBytes = 32 << 10

	// ponytail: a fixed hour; a transfer that needs longer wants this tied to the step's timeout.
	s3TransferTTL = time.Hour

	// A single presigned PUT is S3's limit; past it an upload is multipart.
	s3MaxPutBytes = 5 << 30
	// s3PartSize is a multipart upload's part unless a file needs larger to fit S3's s3MaxParts: large enough that a 5 GB file is under a hundred parts.
	s3PartSize = 64 << 20
	s3MaxParts = 10000
	s3MiB      = 1 << 20

	// s3AbortTimeout bounds giving back a failed multipart upload, which runs after the put's own context may be gone.
	s3AbortTimeout = 30 * time.Second
)

// Everything a transfer is told arrives as environment, never spliced into the script: a key is whatever someone named a file.
const (
	s3EnvURL         = "STEPS_S3_URL"
	s3EnvFile        = "STEPS_S3_FILE"
	s3EnvVersion     = "STEPS_S3_VERSION"
	s3EnvURI         = "STEPS_S3_URI"
	s3EnvPlainURL    = "STEPS_S3_PLAIN_URL"
	s3EnvContentType = "STEPS_S3_CONTENT_TYPE"
	s3EnvConfig      = "STEPS_S3_CONFIG"
)

// The URL reaches curl on its stdin, as a config line: an argument would sit in the worker's process list for the length of the transfer.
const (
	s3NameScript = `set -eu
printf '%s' "$` + s3EnvVersion + `" > version
printf '%s' "$` + s3EnvURI + `" > s3_uri
printf '%s' "$` + s3EnvPlainURL + `" > url
`
	s3FetchScript = `set -eu
printf 'url = "%s"\n' "$` + s3EnvURL + `" | curl --fail --silent --show-error --location --retry 3 --output "./$` + s3EnvFile + `" --config -
`
	s3GetScript = s3FetchScript + s3NameScript
	// Concourse's unpack, in what busybox has too: the kind is read from the first bytes; a tar or zip is extracted and removed; a gzip or bzip2 is decompressed under the name gunzip or bunzip2 gives it (.gz and .bz2 dropped, .tgz to .tar, an unknown suffix refused by gunzip and kept plus .out by bunzip2), then extracted if it holds a tar. It runs before the naming files are written, as upstream's does.
	s3UnpackScript = s3FetchScript + `f=$` + s3EnvFile + `
is_tar() { [ "$(od -An -c -j257 -N5 "./$1" 2>/dev/null | tr -d ' \n')" = ustar ]; }
untar() { tar -xf "./$1" -C . && rm -f "./$1"; }
inflate() {
  "$1" -c "./$f" > "./$2"
  rm -f "./$f"
  if is_tar "$2"; then untar "$2"; fi
}
case $(od -An -tx1 -N4 "./$f" | tr -d ' \n') in
504b0[357]0[468])
  unzip -q -o "./$f" -d . < /dev/null
  rm -f "./$f" ;;
1f8b08*)
  case $f in
  *.tgz) inflate gunzip "${f%.tgz}.tar" ;;
  ?*.gz) inflate gunzip "${f%.gz}" ;;
  *) echo "unpack: $f is gzip, but has no .gz or .tgz suffix for gunzip to take off" >&2; exit 1 ;;
  esac ;;
425a68*)
  case $f in
  ?*.bz2) inflate bunzip2 "${f%.bz2}" ;;
  *) inflate bunzip2 "$f.out" ;;
  esac ;;
*)
  if is_tar "$f"; then untar "$f"; else echo "unpack: not an archive: $f" >&2; exit 1; fi ;;
esac
` + s3NameScript
	s3MatchScript = `set -eu
IFS=
set -- $` + s3EnvFile + `
if [ "$#" -ne 1 ]; then
  echo "params.file matches more than one file:" >&2
  printf '  %s\n' "$@" >&2
  exit 1
fi
if [ ! -f "$1" ]; then
  echo "params.file matches no file: $1" >&2
  exit 1
fi
printf '%s\n' "$1"
wc -c < "$1"
`
	// find's -type f leaves symlinks out: a link out of the directory would upload a file the put was never given.
	s3ListScript = `set -eu
if [ ! -d "./$` + s3EnvFile + `" ]; then
  echo "params.dir is not a directory: $` + s3EnvFile + `" >&2
  exit 1
fi
cd "./$` + s3EnvFile + `"
find . -type f -exec sh -c 'for f; do printf "%s\t%s\n" "$(wc -c < "$f" | tr -d " ")" "$f"; done' sh {} +
`
	// --globoff: curl expands [1-3] and {a,b} in an uploaded file's name as well as in a URL.
	s3PutDirScript = `set -eu
cd "./$` + s3EnvFile + `"
printf '%s' "$` + s3EnvConfig + `" | curl --fail --fail-early --silent --show-error --retry 3 --globoff --config -
`
	// One curl per part, each part cut out by dd in whole MiB into a temporary file: a part needs its length known up front, and curl sends stdin chunked. A "part N" line ahead of each response's headers says whose ETag follows; a last line whose break a transport trimmed is still read.
	s3PartsScript = `set -eu
part=$(mktemp)
trap 'rm -f "$part"' EXIT
printf '%s' "$` + s3EnvConfig + `" | while IFS='	' read -r n skip count link || [ -n "$n" ]; do
  dd if="./$` + s3EnvFile + `" of="$part" bs=1048576 skip="$skip" count="$count" 2>/dev/null
  echo "part $n"
  printf 'url = "%s"\n' "$link" | curl --fail --silent --show-error --retry 3 --globoff --dump-header - --output /dev/null --upload-file "$part" --config -
done
`
	s3PutScript = `set -eu
printf 'url = "%s"\n' "$` + s3EnvURL + `" | curl --fail --silent --show-error --retry 3 --globoff --dump-header - --output /dev/null ${` + s3EnvContentType + `:+--header "Content-Type: $` + s3EnvContentType + `"} --upload-file "./$` + s3EnvFile + `" --config -
`
)

type s3Backend struct {
	// singlePutMax is the largest file one PUT sends; a larger one goes up in parts. Zero is S3's own limit, s3MaxPutBytes.
	singlePutMax int64
	// partSize is a multipart upload's part, rounded up to whole MiB; zero is s3PartSize.
	partSize int64
}

func (s3Backend) check(ctx context.Context, c Call) ([]map[string]any, error) {
	source, client, err := s3For(ctx, c)
	if err != nil {
		return nil, fmt.Errorf("check %q: %w", c.Resource.Name, err)
	}

	defer client.close()

	var versions []map[string]any

	switch {
	case source.Prefix != "":
		// Nothing to find: a folder is only published into, and the load rule refuses a get of one before this is reached.
	case source.VersionedFile != "":
		versions, err = s3CheckVersioned(ctx, client, source, versionField(c.Version, s3VersionIDField))
	default:
		versions, err = s3CheckRegexp(ctx, client, source, versionField(c.Version, s3PathField))
	}

	if err != nil {
		return nil, fmt.Errorf("check %q: %w", c.Resource.Name, err)
	}

	return versions, nil
}

func s3For(ctx context.Context, c Call) (config.S3Source, *s3Client, error) {
	source, err := config.ParseS3Source(c.Resource.Source)
	if err != nil {
		return source, nil, fmt.Errorf("%w", err)
	}

	client, err := newS3Client(ctx, source)

	return source, client, err
}

// s3Pattern is a source's regexp as Concourse reads it: anchored at both ends, each /-separated piece matching one piece of the key.
type s3Pattern struct {
	anchored *regexp.Regexp
	slashes  int
	group    int
}

func newS3Pattern(raw string) (s3Pattern, error) {
	trimmed := strings.TrimSuffix(strings.TrimPrefix(raw, "^"), "$")

	anchored, err := regexp.Compile("^(?:" + trimmed + ")$")
	if err != nil {
		return s3Pattern{}, fmt.Errorf("source.regexp: %w", err)
	}

	group := 1
	if named := anchored.SubexpIndex("version"); named > 0 {
		group = named
	}

	return s3Pattern{anchored: anchored, slashes: strings.Count(trimmed, "/"), group: group}, nil
}

// version is the version a key names, and false for a key the pattern does not match.
func (p s3Pattern) version(key string) (string, bool) {
	if strings.Count(key, "/") != p.slashes {
		return "", false
	}

	match := p.anchored.FindStringSubmatch(key)
	if len(match) <= p.group {
		return "", false
	}

	return match[p.group], true
}

var s3Metachars = regexp.MustCompile(`[\\*.\[\](){}?|^$+]`) //nolint:gochecknoglobals // compiled once, read-only

// s3ListPrefix is the directories a regexp names outright, which is as far as a listing can be narrowed. ponytail: everything under it is listed; Concourse walks one directory level at a time, which lists less beside a large sibling directory.
func s3ListPrefix(raw string) string {
	pieces := strings.Split(strings.TrimPrefix(raw, "^"), "/")
	literal := 0

	for literal < len(pieces)-1 && !s3Metachars.MatchString(pieces[literal]) {
		literal++
	}

	if literal == 0 {
		return ""
	}

	return strings.Join(pieces[:literal], "/") + "/"
}

type s3Candidate struct {
	key     string
	version semiVersion
}

func s3CheckRegexp(ctx context.Context, client *s3Client, source config.S3Source, cursor string) ([]map[string]any, error) {
	pattern, err := newS3Pattern(source.Regexp)
	if err != nil {
		return nil, err
	}

	keys, err := client.list(ctx, s3ListPrefix(source.Regexp))
	if err != nil {
		return nil, err
	}

	candidates, err := s3Candidates(pattern, keys)
	if err != nil || len(candidates) == 0 {
		return nil, err
	}

	from := len(candidates) - 1

	if raw, matched := pattern.version(cursor); matched {
		at, err := parseSemiVersion(raw)
		if err == nil {
			from = slices.IndexFunc(candidates, func(candidate s3Candidate) bool { return candidate.version.Compare(at) >= 0 })
		}
	}

	if from < 0 {
		return nil, nil
	}

	versions := make([]map[string]any, 0, len(candidates)-from)
	for _, candidate := range candidates[from:] {
		versions = append(versions, map[string]any{s3PathField: candidate.key})
	}

	return versions, nil
}

// s3Candidates is the keys the pattern matches, lowest version first.
func s3Candidates(pattern s3Pattern, keys []string) ([]s3Candidate, error) {
	var candidates []s3Candidate

	for _, key := range keys {
		raw, matched := pattern.version(key)
		if !matched {
			continue
		}

		// Concourse's check panics here; failing by name is the same refusal, readable.
		version, err := parseSemiVersion(raw)
		if err != nil {
			return nil, fmt.Errorf("%q matches source.regexp, but %q is not a version it can order (numbers and words separated by dots, e.g. 1.2.3 or 1.2.3-rc.1)", key, raw)
		}

		candidates = append(candidates, s3Candidate{key: key, version: version})
	}

	slices.SortStableFunc(candidates, func(a, b s3Candidate) int { return a.version.Compare(b.version) })

	return candidates, nil
}

func s3CheckVersioned(ctx context.Context, client *s3Client, source config.S3Source, cursor string) ([]map[string]any, error) {
	ids, err := client.versions(ctx, source.VersionedFile)
	if err != nil || len(ids) == 0 {
		return nil, err
	}

	// Newest first: with no cursor, or one the bucket no longer has, only the newest.
	upTo := slices.Index(ids, cursor)
	if cursor == "" || upTo < 0 {
		upTo = 0
	}

	versions := make([]map[string]any, 0, upTo+1)
	for i := upTo; i >= 0; i-- {
		versions = append(versions, map[string]any{s3VersionIDField: ids[i]})
	}

	return versions, nil
}

// s3Object is the one object a get names.
type s3Object struct {
	key, versionID string
	// version is what the version file holds: the number in the name, or the version id.
	version string
}

func s3ObjectFor(source config.S3Source, version map[string]any) (s3Object, error) {
	if source.VersionedFile != "" {
		id := versionField(version, s3VersionIDField)
		if id == "" {
			return s3Object{}, errors.New("the version names no version_id")
		}

		return s3Object{key: source.VersionedFile, versionID: id, version: id}, nil
	}

	pattern, err := newS3Pattern(source.Regexp)
	if err != nil {
		return s3Object{}, err
	}

	key := versionField(version, s3PathField)

	number, matched := pattern.version(key)
	if !matched {
		return s3Object{}, fmt.Errorf("the version's path %q does not match source.regexp", key)
	}

	return s3Object{key: key, version: number}, nil
}

// s3FileName is the name a key's object is written under, refusing one that is not a plain file name here.
func s3FileName(key string) (string, error) {
	name := path.Base(key)
	if name == "." || name == ".." || name == "/" || strings.ContainsAny(name, "\n\r\x00") {
		return "", fmt.Errorf("key %q has no file name to write it under", key)
	}

	return name, nil
}

func (s3Backend) in(ctx context.Context, c Call) error {
	source, client, err := s3For(ctx, c)
	if err != nil {
		return fmt.Errorf("in %q: %w", c.Resource.Name, err)
	}

	defer client.close()

	params, err := config.ParseS3GetParams(c.Params)
	if err != nil {
		return fmt.Errorf("in %q: %w", c.Resource.Name, err)
	}

	object, err := s3ObjectFor(source, c.Version)
	if err != nil {
		return fmt.Errorf("in %q: %w", c.Resource.Name, err)
	}

	name, err := s3FileName(object.key)
	if err != nil {
		return fmt.Errorf("in %q: %w", c.Resource.Name, err)
	}

	target := client.objectURL(object.key)
	if object.versionID != "" {
		target.RawQuery = url.Values{"versionId": {object.versionID}}.Encode()
	}

	signed, err := client.transferURL(ctx, http.MethodGet, target)
	if err != nil {
		return fmt.Errorf("in %q: %w", c.Resource.Name, err)
	}

	shown, err := client.urlFile(ctx, target)
	if err != nil {
		return fmt.Errorf("in %q: %w", c.Resource.Name, err)
	}

	script := s3GetScriptFor(source, params)

	spec := s3RunnerSpec(c.Type)
	spec.Cwd, spec.Workdir, spec.FetchAll = c.Dir, shell.GetDir, true

	err = s3Run(ctx, spec, c.Resource.Name+" in", func(run s3Exec) error {
		_, err := run(script, map[string]string{
			s3EnvURL: signed, s3EnvFile: name, s3EnvVersion: object.version,
			s3EnvURI: "s3://" + source.Bucket + "/" + object.key, s3EnvPlainURL: shown,
		})

		return err
	})
	if err != nil {
		return fmt.Errorf("in %q: %w", c.Resource.Name, err)
	}

	reportFacts(ctx, s3Facts(source, events.Fact{Name: "filename", Value: name}, target))

	return nil
}

// s3GetScriptFor is the script a get runs: the naming files alone under skip_download (a get's own param overriding the source's), which leaves nothing to unpack, as in Concourse.
func s3GetScriptFor(source config.S3Source, params config.S3GetParams) string {
	skip := source.SkipDownload
	if params.SkipDownload != nil {
		skip = *params.SkipDownload
	}

	switch {
	case skip:
		return s3NameScript
	case params.Unpack:
		return s3UnpackScript
	}

	return s3GetScript
}

// s3Facts is what a stage shows beside its version: the object's address too, unless the bucket is private, where Concourse leaves it out.
func s3Facts(source config.S3Source, fact events.Fact, target *url.URL) []events.Fact {
	if source.Private {
		return []events.Fact{fact}
	}

	return []events.Fact{fact, {Name: "url", Value: target.String()}}
}

// s3RunnerSpec is where a transfer runs: the type's image when it names one, a worker's container from the default image, and otherwise curl on the machine itself.
func s3RunnerSpec(rt config.ResourceType) shell.RunnerSpec {
	spec := runnerSpec(rt, nil)
	spec.ContainerImage = config.DefaultS3Image

	return spec
}

// s3Exec runs one script under env on the transfer's runner and answers what it printed.
type s3Exec func(script string, env map[string]string) (string, error)

// s3Run opens the runner a transfer runs on and hands do a way to run scripts there. Each runs under its env and nothing else: the resource's own secrets are replaced on the context, so the commands get links, never the keys.
func s3Run(ctx context.Context, spec shell.RunnerSpec, label string, do func(run s3Exec) error) error {
	runner, err := newRunner(ctx, spec)
	if err != nil {
		return err
	}

	defer shell.CloseRunner(runner, label)

	return do(func(script string, env map[string]string) (string, error) {
		captured, err := shell.RunCaptureReattachable(shell.WithSecretEnv(ctx, env), runner, script)

		return string(captured), err
	})
}

func (b s3Backend) out(ctx context.Context, c Call) (map[string]any, error) {
	source, client, err := s3For(ctx, c)
	if err != nil {
		return nil, fmt.Errorf("out %q: %w", c.Resource.Name, err)
	}

	defer client.close()

	params, err := config.ParseS3PutParams(c.Params)
	if err == nil {
		err = params.CheckFor(source)
	}

	if err != nil {
		return nil, fmt.Errorf("out %q: %w", c.Resource.Name, err)
	}

	spec := s3RunnerSpec(c.Type)
	spec.Cwd, spec.Workdir = c.Dir, shell.PutDir

	var version map[string]any

	err = s3Run(ctx, spec, c.Resource.Name+" out", func(run s3Exec) error {
		var err error

		if source.Prefix != "" {
			version, err = b.putDir(ctx, client, source, params.Dir, run)
		} else {
			version, err = b.putFile(ctx, client, source, params, run)
		}

		return err
	})
	if err != nil {
		return nil, fmt.Errorf("out %q: %w", c.Resource.Name, err)
	}

	return version, nil
}

// putFile uploads the one file params.file matches, as Concourse's put does.
func (b s3Backend) putFile(ctx context.Context, client *s3Client, source config.S3Source, params config.S3PutParams, run s3Exec) (map[string]any, error) {
	matched, err := run(s3MatchScript, map[string]string{s3EnvFile: params.File})
	if err != nil {
		return nil, err
	}

	file, size, err := s3Matched(params.File, matched)
	if err != nil {
		return nil, err
	}

	key := s3PutKey(source, file)

	var id string

	if size > cmp.Or(b.singlePutMax, s3MaxPutBytes) {
		var header http.Header

		header, err = b.putParts(ctx, client, run, s3Upload{key: key, file: file, size: size, contentType: params.ContentType})
		id = header.Get("X-Amz-Version-Id")
	} else {
		id, err = s3PutOne(ctx, client, run, key, file, params.ContentType)
	}

	if err != nil {
		return nil, err
	}

	reportFacts(ctx, s3Facts(source, events.Fact{Name: "filename", Value: path.Base(key)}, client.objectURL(key)))

	if source.VersionedFile == "" {
		return map[string]any{s3PathField: key}, nil
	}

	if id == "" || id == "null" {
		return nil, fmt.Errorf("uploaded %s, but %w", key, errS3Unversioned)
	}

	return map[string]any{s3VersionIDField: id}, nil
}

// s3PutOne uploads file to key in one PUT and answers the version id the bucket gave it.
func s3PutOne(ctx context.Context, client *s3Client, run s3Exec, key, file, contentType string) (string, error) {
	signed, err := client.transferURL(ctx, http.MethodPut, client.objectURL(key))
	if err != nil {
		return "", err
	}

	headers, err := run(s3PutScript, map[string]string{s3EnvFile: file, s3EnvURL: signed, s3EnvContentType: contentType})
	if err != nil {
		return "", err
	}

	return s3VersionID(headers), nil
}

// s3Upload is one file a multipart upload sends: file is its path where the transfer runs.
type s3Upload struct {
	key, file, contentType string
	size                   int64
}

// partFor is the part size a file of size bytes goes up in: whole MiB, and large enough to need no more than s3MaxParts.
func (b s3Backend) partFor(size int64) int64 {
	part := max(cmp.Or(b.partSize, s3PartSize), (size+s3MaxParts-1)/s3MaxParts)

	return (part + s3MiB - 1) / s3MiB * s3MiB
}

// putParts uploads one file in parts: the upload is opened and completed here, and each part is signed here and sent by curl where the file is. A failure gives the upload back, so its parts are not left billed. Answers the complete call's headers.
func (b s3Backend) putParts(ctx context.Context, client *s3Client, run s3Exec, upload s3Upload) (http.Header, error) {
	id, err := client.createUpload(ctx, upload.key, upload.contentType)
	if err != nil {
		return nil, err
	}

	events.Note(ctx, events.NoteInfo, fmt.Sprintf("uploading %s (%d bytes) in parts, as multipart upload %s", upload.key, upload.size, id))

	header, err := b.sendParts(ctx, client, run, upload, id)
	if err == nil {
		return header, nil
	}

	abortCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), s3AbortTimeout)
	defer cancel()

	abortErr := client.abortUpload(abortCtx, upload.key, id)
	if abortErr != nil {
		return nil, fmt.Errorf("%w; and multipart upload %s of %s could not be aborted, so its parts stay in the bucket, billed, until it is aborted or a lifecycle rule removes it: %w", err, id, upload.key, abortErr)
	}

	return nil, err
}

func (b s3Backend) sendParts(ctx context.Context, client *s3Client, run s3Exec, upload s3Upload, id string) (http.Header, error) {
	part := b.partFor(upload.size)
	parts := int((upload.size + part - 1) / part)
	etags := make([]string, 0, parts)

	var batch strings.Builder

	for n := 1; n <= parts; n++ {
		target := client.objectURL(upload.key)
		target.RawQuery = url.Values{"partNumber": {strconv.Itoa(n)}, "uploadId": {id}}.Encode()

		signed, err := client.transferURL(ctx, http.MethodPut, target)
		if err != nil {
			return nil, err
		}

		fmt.Fprintf(&batch, "%d\t%d\t%d\t%s\n", n, int64(n-1)*part/s3MiB, part/s3MiB, signed)

		if batch.Len() < s3BatchBytes && n < parts {
			continue
		}

		answer, err := run(s3PartsScript, map[string]string{s3EnvFile: upload.file, s3EnvConfig: batch.String()})
		if err != nil {
			return nil, err
		}

		etags, err = s3PartETags(etags, answer)
		if err != nil {
			return nil, fmt.Errorf("%s: %w", upload.key, err)
		}

		batch.Reset()
	}

	// A part the script never reached would otherwise complete as a shorter object.
	if len(etags) != parts {
		return nil, fmt.Errorf("%s: %d of its %d parts were sent", upload.key, len(etags), parts)
	}

	return client.completeUpload(ctx, upload.key, id, etags)
}

// s3PartETags adds the ETags the parts script printed to etags, refusing an answer that skips or reorders a part or leaves one without its ETag.
func s3PartETags(etags []string, answer string) ([]string, error) {
	for line := range strings.Lines(answer) {
		line = strings.TrimSpace(line)

		if number, found := strings.CutPrefix(line, "part "); found {
			if number != strconv.Itoa(len(etags)+1) {
				return nil, fmt.Errorf("the upload answered for part %s where part %d was next", number, len(etags)+1)
			}

			etags = append(etags, "")

			continue
		}

		name, value, found := strings.Cut(line, ":")
		if found && len(etags) > 0 && strings.EqualFold(name, "etag") {
			etags[len(etags)-1] = strings.TrimSpace(value)
		}
	}

	for i, etag := range etags {
		if etag == "" {
			return nil, fmt.Errorf("part %d was sent, but the bucket answered no ETag for it", i+1)
		}
	}

	return etags, nil
}

// s3PutKey is the key a put of file lands at: the versioned file, else the regexp's directory, read as the check reads it (a leading ^ is an anchor, not part of the key).
func s3PutKey(source config.S3Source, file string) string {
	if source.VersionedFile != "" {
		return source.VersionedFile
	}

	pattern := strings.TrimPrefix(source.Regexp, "^")

	return pattern[:strings.LastIndex(pattern, "/")+1] + path.Base(file)
}

// putDir uploads every file under dir to source.prefix plus its path inside dir, a batch of signed links per curl, and a file too large for one PUT in parts of its own.
func (b s3Backend) putDir(ctx context.Context, client *s3Client, source config.S3Source, dir string, run s3Exec) (map[string]any, error) {
	listing, err := run(s3ListScript, map[string]string{s3EnvFile: dir})
	if err != nil {
		return nil, err
	}

	files, err := s3Listing(dir, listing)
	if err != nil {
		return nil, err
	}

	var batch strings.Builder

	for _, file := range files {
		if file.size > cmp.Or(b.singlePutMax, s3MaxPutBytes) {
			_, err = b.putParts(ctx, client, run, s3Upload{key: source.Prefix + file.name, file: path.Join(dir, file.name), size: file.size})
			if err != nil {
				return nil, err
			}

			continue
		}

		signed, err := client.transferURL(ctx, http.MethodPut, client.objectURL(source.Prefix+file.name))
		if err != nil {
			return nil, err
		}

		batch.WriteString("url = " + curlQuote(signed) + "\nupload-file = " + curlQuote("./"+file.name) + "\n")

		if batch.Len() >= s3BatchBytes {
			err = s3Flush(run, dir, &batch)
			if err != nil {
				return nil, err
			}
		}
	}

	err = s3Flush(run, dir, &batch)
	if err != nil {
		return nil, err
	}

	reportFacts(ctx, s3Facts(source, events.Fact{Name: s3FilesField, Value: strconv.Itoa(len(files))}, client.objectURL(source.Prefix)))

	return map[string]any{s3PrefixField: source.Prefix, s3FilesField: strconv.Itoa(len(files))}, nil
}

// s3Flush has one curl upload the files batch names, if it names any, and empties it.
func s3Flush(run s3Exec, dir string, batch *strings.Builder) error {
	if batch.Len() == 0 {
		return nil
	}

	_, err := run(s3PutDirScript, map[string]string{s3EnvFile: dir, s3EnvConfig: batch.String()})
	batch.Reset()

	return err
}

// curlQuote is value as a quoted parameter in a curl config file.
func curlQuote(value string) string {
	return `"` + strings.NewReplacer(`\`, `\\`, `"`, `\"`, "\t", `\t`).Replace(value) + `"`
}

// s3Listed is one file under a put's dir: its path inside dir and its size.
type s3Listed struct {
	name string
	size int64
}

// s3Listing reads the list script's answer, a size and a path per line, into the files inside dir, sorted by path. A line that is neither is a file name holding a line break, which no listing can carry.
func s3Listing(dir, answer string) ([]s3Listed, error) {
	var files []s3Listed

	for line := range strings.Lines(answer) {
		size, name, found := strings.Cut(strings.TrimSuffix(line, "\n"), "\t")

		bytes, err := strconv.ParseInt(size, 10, 64)
		if err != nil || !found || !strings.HasPrefix(name, "./") {
			return nil, fmt.Errorf("could not read the files under params.dir %q (a file name with a line break in it?): %q", dir, line)
		}

		files = append(files, s3Listed{name: strings.TrimPrefix(name, "./"), size: bytes})
	}

	if len(files) == 0 {
		return nil, fmt.Errorf("params.dir %q holds no files, so there is nothing to publish", dir)
	}

	slices.SortFunc(files, func(a, b s3Listed) int { return strings.Compare(a.name, b.name) })

	return files, nil
}

// s3Matched reads the match script's answer: the one file the glob named, and its size.
func s3Matched(pattern, answer string) (string, int64, error) {
	file, size, _ := strings.Cut(strings.TrimSuffix(answer, "\n"), "\n")

	var bytes int64

	_, err := fmt.Sscan(size, &bytes)
	if err != nil || file == "" {
		return "", 0, fmt.Errorf("could not read which file params.file %q matched: %q", pattern, answer)
	}

	return file, bytes, nil
}

// s3VersionID reads the version S3 gave an upload from the response headers curl printed.
func s3VersionID(headers string) string {
	for line := range strings.Lines(headers) {
		name, value, found := strings.Cut(line, ":")
		if found && strings.EqualFold(strings.TrimSpace(name), "x-amz-version-id") {
			return strings.TrimSpace(value)
		}
	}

	return ""
}
