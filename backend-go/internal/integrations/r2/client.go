package r2

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/integrations/httpx"
)

// ErrObjectNotFound is returned by HeadObject when S3/R2 responds with HTTP 404.
var ErrObjectNotFound = errors.New("r2 object not found")

// ListedObject holds one S3 ListObjectsV2 entry.
type ListedObject struct {
	Key  string
	ETag string
}

// ListObjectsResult holds one ListObjectsV2 page.
type ListObjectsResult struct {
	Objects               []ListedObject
	NextContinuationToken string
	IsTruncated           bool
}

// S3Client abstracts the subset of S3/R2 operations used by R2 sync and health probe.
type S3Client interface {
	HeadBucket(ctx context.Context, bucket string) error
	ListObjectsV2(ctx context.Context, bucket, prefix, continuationToken string, maxKeys int) (ListObjectsResult, error)
	HeadObject(ctx context.Context, bucket, key string) (etag string, err error)
	PutObjectFile(ctx context.Context, bucket, key, filePath, contentType string, metadata map[string]string) error
	PutObjectBytes(ctx context.Context, bucket, key string, body []byte, contentType string, metadata map[string]string) error
	DeleteObject(ctx context.Context, bucket, key string) error
}

// HTTPS3Client implements S3Client via stdlib net/http with AWS SigV4 path-style signing.
type HTTPS3Client struct {
	eff        EffectiveSettings
	httpClient *http.Client
	nowFn      func() time.Time
}

// NewHTTPS3Client constructs a SigV4 S3/R2 HTTP client using httpx's SSRF-safe transport.
func NewHTTPS3Client(eff EffectiveSettings, maxPoolConns int, customClient *http.Client) *HTTPS3Client {
	hc := customClient
	if hc == nil {
		tr := httpx.NewSafeTransport(httpx.TransportOptions{
			MaxConnsPerHost: NormalizeConcurrency(maxPoolConns),
		})
		hc = &http.Client{
			Transport: tr,
			Timeout:   120 * time.Second,
			CheckRedirect: func(*http.Request, []*http.Request) error {
				return http.ErrUseLastResponse
			},
		}
	}
	return &HTTPS3Client{
		eff:        eff,
		httpClient: hc,
		nowFn:      time.Now,
	}
}

// upperHex maps a nibble to its uppercase ASCII hex digit.
const upperHex = "0123456789ABCDEF"

func awsPercentEncode(s string, encodeSlash bool) string {
	var b strings.Builder
	b.Grow(len(s))
	for i := 0; i < len(s); i++ {
		c := s[i]
		isUnreserved := (c >= 'A' && c <= 'Z') || (c >= 'a' && c <= 'z') || (c >= '0' && c <= '9') || c == '-' || c == '_' || c == '.' || c == '~'
		if isUnreserved || (!encodeSlash && c == '/') {
			b.WriteByte(c)
		} else {
			b.WriteByte('%')
			b.WriteByte(upperHex[c>>4])
			b.WriteByte(upperHex[c&0x0f])
		}
	}
	return b.String()
}

func (c *HTTPS3Client) buildObjectURL(bucket, key string, query url.Values) (string, string, string, error) {
	base, err := url.Parse(c.eff.EndpointURL)
	if err != nil {
		return "", "", "", err
	}
	basePath := strings.TrimRight(base.Path, "/")
	rawPath := basePath + "/" + awsPercentEncode(bucket, true)
	if key != "" {
		trimmedKey := strings.TrimLeft(key, "/")
		rawPath += "/" + awsPercentEncode(trimmedKey, false)
	}
	if rawPath == "" {
		rawPath = "/"
	}

	var canonicalQuery string
	if len(query) > 0 {
		keys := make([]string, 0, len(query))
		for k := range query {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		var qParts []string
		for _, k := range keys {
			vals := append([]string(nil), query[k]...)
			sort.Strings(vals)
			for _, v := range vals {
				qParts = append(qParts, awsPercentEncode(k, true)+"="+awsPercentEncode(v, true))
			}
		}
		canonicalQuery = strings.Join(qParts, "&")
	}

	full := base.Scheme + "://" + base.Host + rawPath
	if canonicalQuery != "" {
		full += "?" + canonicalQuery
	}
	return full, rawPath, canonicalQuery, nil
}

func hmacSHA256(key []byte, data string) []byte {
	mac := hmac.New(sha256.New, key)
	_, _ = mac.Write([]byte(data))
	return mac.Sum(nil)
}

func sigV4SigningKey(secretKey, dateStamp, region, service string) []byte {
	kDate := hmacSHA256([]byte("AWS4"+secretKey), dateStamp)
	kRegion := hmacSHA256(kDate, region)
	kService := hmacSHA256(kRegion, service)
	return hmacSHA256(kService, "aws4_request")
}

func (c *HTTPS3Client) signAndDo(
	ctx context.Context,
	method string,
	bucket string,
	key string,
	query url.Values,
	headers map[string]string,
	bodyFactory func() (io.ReadCloser, int64, string, error),
) (*http.Response, error) {
	fullURL, canonicalURI, canonicalQuery, err := c.buildObjectURL(bucket, key, query)
	if err != nil {
		return nil, err
	}

	var bodyRC io.ReadCloser
	var contentLen int64
	var payloadHash string
	if bodyFactory != nil {
		var err error
		bodyRC, contentLen, payloadHash, err = bodyFactory()
		if err != nil {
			return nil, err
		}
	} else {
		sum := sha256.Sum256(nil)
		payloadHash = hex.EncodeToString(sum[:])
	}

	req, err := http.NewRequestWithContext(ctx, method, fullURL, bodyRC)
	if err != nil {
		if bodyRC != nil {
			_ = bodyRC.Close()
		}
		return nil, err
	}
	if bodyRC != nil {
		req.ContentLength = contentLen
	}

	now := c.nowFn().UTC()
	amzDate := now.Format("20060102T150405Z")
	dateStamp := now.Format("20060102")

	req.Header.Set("x-amz-date", amzDate)
	req.Header.Set("x-amz-content-sha256", payloadHash)

	canonicalHeaderMap := map[string]string{
		"host":                 req.URL.Host,
		"x-amz-content-sha256": payloadHash,
		"x-amz-date":           amzDate,
	}
	for k, v := range headers {
		lk := strings.ToLower(strings.TrimSpace(k))
		tv := strings.TrimSpace(v)
		req.Header.Set(k, tv)
		canonicalHeaderMap[lk] = tv
	}

	headerKeys := make([]string, 0, len(canonicalHeaderMap))
	for k := range canonicalHeaderMap {
		headerKeys = append(headerKeys, k)
	}
	sort.Strings(headerKeys)

	var canonHeadersBuf strings.Builder
	for _, k := range headerKeys {
		canonHeadersBuf.WriteString(k)
		canonHeadersBuf.WriteByte(':')
		canonHeadersBuf.WriteString(canonicalHeaderMap[k])
		canonHeadersBuf.WriteByte('\n')
	}
	signedHeaders := strings.Join(headerKeys, ";")

	canonicalReq := strings.Join([]string{
		method,
		canonicalURI,
		canonicalQuery,
		canonHeadersBuf.String(),
		signedHeaders,
		payloadHash,
	}, "\n")

	reqSum := sha256.Sum256([]byte(canonicalReq))
	scope := dateStamp + "/" + c.eff.Region + "/s3/aws4_request"
	stringToSign := strings.Join([]string{
		"AWS4-HMAC-SHA256",
		amzDate,
		scope,
		hex.EncodeToString(reqSum[:]),
	}, "\n")

	signingKey := sigV4SigningKey(c.eff.SecretAccessKey, dateStamp, c.eff.Region, "s3")
	sig := hex.EncodeToString(hmacSHA256(signingKey, stringToSign))
	authHeader := fmt.Sprintf("AWS4-HMAC-SHA256 Credential=%s/%s, SignedHeaders=%s, Signature=%s",
		c.eff.AccessKeyID, scope, signedHeaders, sig)
	req.Header.Set("Authorization", authHeader)

	return c.httpClient.Do(req)
}

func s3StatusError(action string, resp *http.Response) error {
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
	return fmt.Errorf("%s failed: HTTP %d %s", action, resp.StatusCode, strings.TrimSpace(string(body)))
}

// drainAndClose drains the remaining response body (bounded, so an oversized
// error stream cannot stall the caller) and closes it, keeping the pooled
// connection reusable. Callers must read any error body BEFORE draining:
// once drained, s3StatusError would only see an empty body.
func drainAndClose(body io.ReadCloser) {
	_, _ = io.Copy(io.Discard, io.LimitReader(body, 1<<20))
	_ = body.Close()
}

// HeadBucket implements S3Client.HeadBucket.
func (c *HTTPS3Client) HeadBucket(ctx context.Context, bucket string) error {
	resp, err := c.signAndDo(ctx, http.MethodHead, bucket, "", nil, nil, nil)
	if err != nil {
		return err
	}
	if resp.StatusCode >= 200 && resp.StatusCode < 300 {
		drainAndClose(resp.Body)
		return nil
	}
	statusErr := s3StatusError("HeadBucket", resp)
	drainAndClose(resp.Body)
	return statusErr
}

type listBucketResultXML struct {
	IsTruncated           bool   `xml:"IsTruncated"`
	NextContinuationToken string `xml:"NextContinuationToken"`
	Contents              []struct {
		Key  string `xml:"Key"`
		ETag string `xml:"ETag"`
	} `xml:"Contents"`
}

// ListObjectsV2 implements S3Client.ListObjectsV2.
func (c *HTTPS3Client) ListObjectsV2(ctx context.Context, bucket, prefix, continuationToken string, maxKeys int) (ListObjectsResult, error) {
	q := url.Values{}
	q.Set("list-type", "2")
	if prefix != "" {
		q.Set("prefix", prefix)
	}
	if continuationToken != "" {
		q.Set("continuation-token", continuationToken)
	}
	if maxKeys > 0 {
		q.Set("max-keys", strconv.Itoa(maxKeys))
	}

	resp, err := c.signAndDo(ctx, http.MethodGet, bucket, "", q, nil, nil)
	if err != nil {
		return ListObjectsResult{}, err
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return ListObjectsResult{}, s3StatusError("ListObjectsV2", resp)
	}
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 16*1024*1024))
	if err != nil {
		return ListObjectsResult{}, err
	}
	var parsed listBucketResultXML
	if err := xml.Unmarshal(raw, &parsed); err != nil {
		return ListObjectsResult{}, fmt.Errorf("parse ListObjectsV2 XML: %w", err)
	}
	out := ListObjectsResult{
		IsTruncated:           parsed.IsTruncated,
		NextContinuationToken: parsed.NextContinuationToken,
		Objects:               make([]ListedObject, 0, len(parsed.Contents)),
	}
	for _, item := range parsed.Contents {
		out.Objects = append(out.Objects, ListedObject{
			Key:  item.Key,
			ETag: strings.Trim(strings.TrimSpace(item.ETag), `"`),
		})
	}
	return out, nil
}

// HeadObject implements S3Client.HeadObject.
func (c *HTTPS3Client) HeadObject(ctx context.Context, bucket, key string) (string, error) {
	resp, err := c.signAndDo(ctx, http.MethodHead, bucket, key, nil, nil, nil)
	if err != nil {
		return "", err
	}
	if resp.StatusCode == http.StatusNotFound {
		drainAndClose(resp.Body)
		return "", ErrObjectNotFound
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		err := s3StatusError("HeadObject", resp)
		drainAndClose(resp.Body)
		return "", err
	}
	etag := strings.Trim(strings.TrimSpace(resp.Header.Get("ETag")), `"`)
	drainAndClose(resp.Body)
	return etag, nil
}

// PutObjectFile uploads filePath streaming from disk using AWS SigV4 UNSIGNED-PAYLOAD.
func (c *HTTPS3Client) PutObjectFile(ctx context.Context, bucket, key, filePath, contentType string, metadata map[string]string) error {
	headers := make(map[string]string, len(metadata)+1)
	if contentType != "" {
		headers["content-type"] = contentType
	}
	for k, v := range metadata {
		headers["x-amz-meta-"+strings.ToLower(k)] = v
	}

	resp, err := c.signAndDo(ctx, http.MethodPut, bucket, key, nil, headers, func() (io.ReadCloser, int64, string, error) {
		f, err := os.Open(filePath)
		if err != nil {
			return nil, 0, "", err
		}
		info, err := f.Stat()
		if err != nil {
			_ = f.Close()
			return nil, 0, "", err
		}
		return f, info.Size(), "UNSIGNED-PAYLOAD", nil
	})
	if err != nil {
		return err
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		err := s3StatusError("PutObject", resp)
		drainAndClose(resp.Body)
		return err
	}
	drainAndClose(resp.Body)
	return nil
}

// PutObjectBytes implements S3Client.PutObjectBytes.
func (c *HTTPS3Client) PutObjectBytes(ctx context.Context, bucket, key string, body []byte, contentType string, metadata map[string]string) error {
	headers := make(map[string]string, len(metadata)+1)
	if contentType != "" {
		headers["content-type"] = contentType
	}
	for k, v := range metadata {
		headers["x-amz-meta-"+strings.ToLower(k)] = v
	}

	resp, err := c.signAndDo(ctx, http.MethodPut, bucket, key, nil, headers, func() (io.ReadCloser, int64, string, error) {
		sum := sha256.Sum256(body)
		return io.NopCloser(bytes.NewReader(body)), int64(len(body)), hex.EncodeToString(sum[:]), nil
	})
	if err != nil {
		return err
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		err := s3StatusError("PutObject", resp)
		drainAndClose(resp.Body)
		return err
	}
	drainAndClose(resp.Body)
	return nil
}

// DeleteObject implements S3Client.DeleteObject.
func (c *HTTPS3Client) DeleteObject(ctx context.Context, bucket, key string) error {
	resp, err := c.signAndDo(ctx, http.MethodDelete, bucket, key, nil, nil, nil)
	if err != nil {
		return err
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		err := s3StatusError("DeleteObject", resp)
		drainAndClose(resp.Body)
		return err
	}
	drainAndClose(resp.Body)
	return nil
}
