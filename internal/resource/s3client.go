package resource

import (
	"bytes"
	"context"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	v4 "github.com/aws/aws-sdk-go-v2/aws/signer/v4"
	awsconfig "github.com/aws/aws-sdk-go-v2/config"
	"github.com/aws/smithy-go/encoding/httpbinding"

	"github.com/jtarchie/steps/internal/config"
	"github.com/jtarchie/steps/internal/httpspan"
	"github.com/jtarchie/steps/internal/redact"
	"github.com/jtarchie/steps/internal/shell"
)

// s3Client signs URLs for one bucket and lists it. Every request, its own included, is a presigned URL: one signing path, and the one a transfer on another machine is handed.
type s3Client struct {
	source config.S3Source
	// creds is nil for an anonymous source, whose URLs go out unsigned.
	creds *aws.Credentials
	http  *http.Client
}

// s3ListTTL bounds a URL this process fetches at once.
const s3ListTTL = time.Minute

func newS3Client(ctx context.Context, source config.S3Source) (*s3Client, error) {
	client := &s3Client{source: source, http: &http.Client{Transport: httpspan.Transport(&http.Transport{Proxy: http.ProxyFromEnvironment, ResponseHeaderTimeout: 30 * time.Second}, httpspan.Path)}}

	if source.AccessKeyIDEnv == "" {
		if source.EnableAWSCredsProvider {
			err := client.machineCredential(ctx)
			if err != nil {
				return nil, err
			}
		}

		return client, nil
	}

	secrets := shell.SecretEnv(ctx)
	read := func(field, name string) (string, error) {
		value, ok := secrets[name]
		if !ok {
			value = os.Getenv(name)
		}

		if value == "" {
			return "", fmt.Errorf("$%s is not set (source.%s)", name, field)
		}

		return value, nil
	}

	creds := aws.Credentials{}

	var err error

	creds.AccessKeyID, err = read("access_key_id_env", source.AccessKeyIDEnv)
	if err != nil {
		return nil, err
	}

	creds.SecretAccessKey, err = read("secret_access_key_env", source.SecretAccessKeyEnv)
	if err != nil {
		return nil, err
	}

	if source.SessionTokenEnv != "" {
		creds.SessionToken, err = read("session_token_env", source.SessionTokenEnv)
		if err != nil {
			return nil, err
		}
	}

	client.creds = &creds

	return client, nil
}

// machineCredential is the credential the AWS SDK's default chain finds on this machine, read once: a link signed with a temporary one stops working when it expires, whatever its own expiry says.
func (c *s3Client) machineCredential(ctx context.Context) error {
	cfg, err := awsconfig.LoadDefaultConfig(ctx, awsconfig.WithRegion(c.source.Region()))
	if err != nil {
		return fmt.Errorf("source.enable_aws_creds_provider: reading this machine's AWS configuration: %w", err)
	}

	creds, err := cfg.Credentials.Retrieve(ctx)
	if err != nil {
		return fmt.Errorf("source.enable_aws_creds_provider: this machine has no AWS credential to sign with: %w", err)
	}

	c.creds = &creds

	return nil
}

func (c *s3Client) close() { c.http.CloseIdleConnections() }

// bucketURL addresses the bucket, its path ending in a slash. ponytail: the aws partition only; a cn- or gov region's host suffix needs resolving here.
func (c *s3Client) bucketURL() *url.URL {
	base := "https://s3." + c.source.Region() + ".amazonaws.com"
	if c.source.Endpoint != "" {
		base = strings.TrimSuffix(c.source.Endpoint, "/")
	}

	target, err := url.Parse(base)
	if err != nil {
		// Unreachable: config checked the endpoint, and the rest is ours.
		target = &url.URL{Scheme: "https"}
	}

	target.Path = "/"

	// A dotted bucket as a host name fails TLS against S3's wildcard certificate, so over https it goes in the path, as the AWS SDK Concourse's resource uses does.
	if c.source.UsePathStyle || (target.Scheme == "https" && strings.Contains(c.source.Bucket, ".")) {
		target.Path = "/" + c.source.Bucket + "/"
	} else {
		target.Host = c.source.Bucket + "." + target.Host
	}

	return target
}

func (c *s3Client) objectURL(key string) *url.URL {
	target := c.bucketURL()
	// SigV4's escaping, not net/url's: S3 re-encodes the path this way before checking the signature.
	target.Path, target.RawPath = target.Path+key, target.Path+httpbinding.EscapePath(key, false)

	return target
}

// presign is target as a URL good for ttl that method may be sent to with no credential; an anonymous source's is target itself.
func (c *s3Client) presign(ctx context.Context, method string, target *url.URL, ttl time.Duration) (string, error) {
	if c.creds == nil {
		return target.String(), nil
	}

	signed := *target
	query := signed.Query()
	query.Set("X-Amz-Expires", strconv.Itoa(int(ttl.Seconds())))
	signed.RawQuery = query.Encode()

	request, err := http.NewRequestWithContext(ctx, method, signed.String(), nil)
	if err != nil {
		return "", fmt.Errorf("s3: %w", err)
	}

	// S3 signs the path as sent, not escaped a second time.
	signer := v4.NewSigner(func(o *v4.SignerOptions) { o.DisableURIPathEscaping = true })

	out, _, err := signer.PresignHTTP(ctx, *c.creds, request, "UNSIGNED-PAYLOAD", "s3", c.source.Region(), time.Now())
	if err != nil {
		return "", fmt.Errorf("s3: signing: %w", err)
	}

	return out, nil
}

// transferURL is a link a transfer on another machine is handed, good for s3TransferTTL and kept out of whatever that transfer prints.
func (c *s3Client) transferURL(ctx context.Context, method string, target *url.URL) (string, error) {
	return c.maskedURL(ctx, method, target, s3TransferTTL)
}

// maskedURL is a presigned link registered as a secret, so no output shows it; an anonymous source's plain one is no credential and stays readable.
func (c *s3Client) maskedURL(ctx context.Context, method string, target *url.URL, ttl time.Duration) (string, error) {
	signed, err := c.presign(ctx, method, target, ttl)
	if err == nil && c.creds != nil {
		redact.SecretsFrom(ctx).Add(signed)
	}

	return signed, err
}

// s3SharedTTL is how long a private source's url file stays good, Concourse's 24 hours.
const s3SharedTTL = 24 * time.Hour

// urlFile is what a get writes to its url file: target itself, or for a private source a GET link good for s3SharedTTL.
func (c *s3Client) urlFile(ctx context.Context, target *url.URL) (string, error) {
	if !c.source.Private {
		return target.String(), nil
	}

	return c.maskedURL(ctx, http.MethodGet, target, s3SharedTTL)
}

// s3MaxListBody bounds one page of a listing held in memory; a page is at most 1000 entries.
const s3MaxListBody = 16 << 20

func (c *s3Client) getXML(ctx context.Context, query url.Values, out any) error {
	target := c.bucketURL()
	target.RawQuery = query.Encode()

	body, _, err := c.send(ctx, http.MethodGet, target, nil, nil)
	if err != nil {
		return err
	}

	err = xml.Unmarshal(body, out)
	if err != nil {
		return fmt.Errorf("s3: bucket %q: reading the listing: %w", c.source.Bucket, err)
	}

	return nil
}

// send makes one request from this process, presigned like every other, and answers the body and headers of a 2xx. A 200 whose body is an <Error> is a failure too: S3 answers a CompleteMultipartUpload that fails after it began that way.
func (c *s3Client) send(ctx context.Context, method string, target *url.URL, header http.Header, payload []byte) ([]byte, http.Header, error) {
	signed, err := c.presign(ctx, method, target, s3ListTTL)
	if err != nil {
		return nil, nil, err
	}

	request, err := http.NewRequestWithContext(ctx, method, signed, bytes.NewReader(payload))
	if err != nil {
		return nil, nil, fmt.Errorf("s3: %w", err)
	}

	maps.Copy(request.Header, header)

	response, err := c.http.Do(request)
	if err != nil {
		// A *url.Error spells the whole URL, signature included.
		var urlErr *url.Error
		if errors.As(err, &urlErr) {
			err = urlErr.Err
		}

		return nil, nil, fmt.Errorf("s3: bucket %q: %w", c.source.Bucket, err)
	}

	defer func() { _ = response.Body.Close() }()

	body, err := io.ReadAll(io.LimitReader(response.Body, s3MaxListBody))
	if err != nil {
		return nil, nil, fmt.Errorf("s3: bucket %q: %w", c.source.Bucket, err)
	}

	var failure struct {
		XMLName xml.Name `xml:"Error"`
		Code    string   `xml:"Code"`
		Message string   `xml:"Message"`
	}

	failed := xml.Unmarshal(body, &failure) == nil

	if response.StatusCode/100 != 2 || failed {
		return nil, nil, fmt.Errorf("s3: bucket %q: %s: %s %s", c.source.Bucket, response.Status, failure.Code, failure.Message)
	}

	return body, response.Header, nil
}

// list is every key under prefix.
func (c *s3Client) list(ctx context.Context, prefix string) ([]string, error) {
	var keys []string

	token := ""

	for {
		query := url.Values{"list-type": {"2"}, "prefix": {prefix}}
		if token != "" {
			query.Set("continuation-token", token)
		}

		var page struct {
			IsTruncated           bool   `xml:"IsTruncated"`
			NextContinuationToken string `xml:"NextContinuationToken"`
			Contents              []struct {
				Key string `xml:"Key"`
			} `xml:"Contents"`
		}

		err := c.getXML(ctx, query, &page)
		if err != nil {
			return nil, err
		}

		for _, object := range page.Contents {
			keys = append(keys, object.Key)
		}

		if !page.IsTruncated || page.NextContinuationToken == "" {
			return keys, nil
		}

		token = page.NextContinuationToken
	}
}

// errS3Unversioned is a versioned_file in a bucket that keeps no versions.
var errS3Unversioned = errors.New("the bucket is not versioned; turn versioning on, or use source.regexp")

type s3ObjectVersion struct {
	Key       string `xml:"Key"`
	VersionID string `xml:"VersionId"`
}

// appendVersionIDs adds key's ids from one listing page to ids. A "null" behind real ids is an object written before versioning was turned on: history, not a reason to refuse. Newest, it is a bucket keeping no versions now.
func appendVersionIDs(ids []string, key string, page []s3ObjectVersion) ([]string, error) {
	for _, version := range page {
		if version.Key != key {
			continue
		}

		if version.VersionID == "" || version.VersionID == "null" {
			if len(ids) == 0 {
				return nil, errS3Unversioned
			}

			continue
		}

		ids = append(ids, version.VersionID)
	}

	return ids, nil
}

// versions is every version id of key, newest first.
func (c *s3Client) versions(ctx context.Context, key string) ([]string, error) {
	var ids []string

	keyMarker, versionMarker := "", ""

	for {
		query := url.Values{"versions": {""}, "prefix": {key}}
		if keyMarker != "" {
			query.Set("key-marker", keyMarker)
			query.Set("version-id-marker", versionMarker)
		}

		var page struct {
			IsTruncated         bool              `xml:"IsTruncated"`
			NextKeyMarker       string            `xml:"NextKeyMarker"`
			NextVersionIDMarker string            `xml:"NextVersionIdMarker"`
			Versions            []s3ObjectVersion `xml:"Version"`
		}

		err := c.getXML(ctx, query, &page)
		if err != nil {
			return nil, err
		}

		ids, err = appendVersionIDs(ids, key, page.Versions)
		if err != nil {
			return nil, err
		}

		if !page.IsTruncated || page.NextKeyMarker == "" {
			return ids, nil
		}

		keyMarker, versionMarker = page.NextKeyMarker, page.NextVersionIDMarker
	}
}

// uploadURL is key's address with query, which names a multipart upload.
func (c *s3Client) uploadURL(key string, query url.Values) *url.URL {
	target := c.objectURL(key)
	target.RawQuery = query.Encode()

	return target
}

// createUpload opens a multipart upload of key and answers its id. A Content-Type is given here, not with the parts.
func (c *s3Client) createUpload(ctx context.Context, key, contentType string) (string, error) {
	header := http.Header{}
	if contentType != "" {
		header.Set("Content-Type", contentType)
	}

	body, _, err := c.send(ctx, http.MethodPost, c.uploadURL(key, url.Values{"uploads": {""}}), header, nil)
	if err != nil {
		return "", fmt.Errorf("opening a multipart upload of %s: %w", key, err)
	}

	var answer struct {
		UploadID string `xml:"UploadId"`
	}

	err = xml.Unmarshal(body, &answer)
	if err != nil || answer.UploadID == "" {
		return "", fmt.Errorf("opening a multipart upload of %s: the bucket answered no upload id: %q", key, body)
	}

	return answer.UploadID, nil
}

// completeUpload joins the parts of upload id, whose ETags are in part order, into key, and answers the response's headers.
func (c *s3Client) completeUpload(ctx context.Context, key, id string, etags []string) (http.Header, error) {
	type part struct {
		PartNumber int    `xml:"PartNumber"`
		ETag       string `xml:"ETag"`
	}

	request := struct {
		XMLName xml.Name `xml:"CompleteMultipartUpload"`
		Parts   []part   `xml:"Part"`
	}{}

	for i, etag := range etags {
		request.Parts = append(request.Parts, part{PartNumber: i + 1, ETag: etag})
	}

	body, err := xml.Marshal(request)
	if err != nil {
		return nil, fmt.Errorf("completing the multipart upload of %s: %w", key, err)
	}

	_, header, err := c.send(ctx, http.MethodPost, c.uploadURL(key, url.Values{"uploadId": {id}}), http.Header{"Content-Type": {"application/xml"}}, body)
	if err != nil {
		return nil, fmt.Errorf("completing the multipart upload of %s: %w", key, err)
	}

	return header, nil
}

// abortUpload gives back upload id of key and the parts it holds.
func (c *s3Client) abortUpload(ctx context.Context, key, id string) error {
	_, _, err := c.send(ctx, http.MethodDelete, c.uploadURL(key, url.Values{"uploadId": {id}}), nil, nil)

	return err
}
