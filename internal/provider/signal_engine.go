// Copyright (c) 2026 cdktn-io
// SPDX-License-Identifier: MPL-2.0

package provider

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	mathrand "math/rand"
	"sort"
	"strings"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/credentials"
	"github.com/aws/aws-sdk-go-v2/service/autoscaling"
	"github.com/aws/aws-sdk-go-v2/service/ec2"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	s3types "github.com/aws/aws-sdk-go-v2/service/s3/types"
	"github.com/aws/smithy-go"
	"github.com/hashicorp/terraform-plugin-log/tflog"
)

const (
	// signalBodyMaxBytes caps one signal object, matching the custom-resource
	// response limit; cfn-signal's own bodies are far smaller.
	signalBodyMaxBytes = 4096
	// signalMaxPresign is SigV4's longest presigned-URL lifetime.
	signalMaxPresign          = 7 * 24 * time.Hour
	signalDefaultPollInterval = 2 * time.Second
	signalMaxErrorBackoff     = 30 * time.Second
	signalKeyInfix            = "cfncompat/signals/"
	// signalKeyExpiry tags the last key segment with the URL's expiry, so a
	// handle id cannot name a key without the expiry its URL was signed for.
	signalKeyExpiry       = "/until-"
	signalKeyExpiryLayout = "20060102T150405Z"
	// signalTargetLookupWindow bounds retries of a target that EC2 or Auto
	// Scaling does not list yet (eventual consistency right after create).
	signalTargetLookupWindow = 2 * time.Minute

	signalTargetEC2Instance = "AWS::EC2::Instance"
	signalTargetASG         = "AWS::AutoScaling::AutoScalingGroup"
)

// signalObjectVersion is one entry of ListObjectVersions for the handle key.
type signalObjectVersion struct {
	VersionID    string
	LastModified time.Time
	Size         int64
	DeleteMarker bool
}

// signalSession is one retrieved credential set; Expiry is zero when the
// credentials do not expire. A presigned URL is bound to it.
type signalSession struct {
	Credentials aws.Credentials
	Expiry      time.Time
}

// signalStore is the S3 surface of the signal engine; faked in tests.
type signalStore interface {
	BucketVersioning(ctx context.Context, bucket string) (string, error)
	SigningSession(ctx context.Context) (signalSession, error)
	PresignPut(ctx context.Context, session signalSession, bucket, key string, expires time.Duration) (string, error)
	// ListVersions returns versions and delete markers of exactly key, in
	// S3's order (most recently stored first).
	ListVersions(ctx context.Context, bucket, key string) ([]signalObjectVersion, error)
	// GetVersion reads at most maxBytes+1 bytes of one version.
	GetVersion(ctx context.Context, bucket, key, versionID string, maxBytes int64) ([]byte, error)
	DeleteVersion(ctx context.Context, bucket, key, versionID string) error
}

// signalTargetAPI resolves the time before which signals cannot belong to
// the target; faked in tests.
type signalTargetAPI interface {
	InstanceLaunchTime(ctx context.Context, instanceID string) (time.Time, error)
	GroupCreatedTime(ctx context.Context, groupName string) (time.Time, error)
}

// signalEngine implements both wait-condition resources.
type signalEngine struct {
	store   signalStore
	targets signalTargetAPI

	now          func() time.Time
	pollInterval time.Duration
	// lookupWindow and lookupInterval bound the target lookup retries.
	lookupWindow   time.Duration
	lookupInterval time.Duration
}

func newSignalEngine(store signalStore, targets signalTargetAPI) *signalEngine {
	return &signalEngine{store: store, targets: targets}
}

func (e *signalEngine) clock() time.Time {
	if e.now != nil {
		return e.now()
	}
	return time.Now()
}

// --- handle -----------------------------------------------------------------

type handleRequest struct {
	Bucket    string
	KeyPrefix string
	ExpiresIn time.Duration
}

type handleResult struct {
	ID        string
	Key       string
	URL       string
	ExpiresAt time.Time
	Warnings  []string
}

// CreateHandle checks the bucket is versioned and presigns a PUT for a new
// key that records the URL's expiry, which the wait reads from the handle id.
func (e *signalEngine) CreateHandle(ctx context.Context, req handleRequest) (handleResult, error) {
	if req.Bucket == "" {
		return handleResult{}, errors.New("no S3 bucket configured for signals: set bucket on this " +
			"cfncompat_wait_condition_handle or signal_bucket on the provider")
	}
	status, err := e.store.BucketVersioning(ctx, req.Bucket)
	if err != nil {
		return handleResult{}, fmt.Errorf("reading versioning of bucket %q: %w", req.Bucket, err)
	}
	if status != string(s3types.BucketVersioningStatusEnabled) {
		if status == "" {
			status = "never enabled"
		}
		return handleResult{}, fmt.Errorf("bucket %q has versioning %s; signals need versioning Enabled, "+
			"because every signal is a PUT to the same key and only versioning keeps each one", req.Bucket, status)
	}
	if req.ExpiresIn <= 0 || req.ExpiresIn > signalMaxPresign {
		req.ExpiresIn = signalMaxPresign
	}
	id, err := newCustomResourceRequestID()
	if err != nil {
		return handleResult{}, err
	}
	session, err := e.store.SigningSession(ctx)
	if err != nil {
		return handleResult{}, fmt.Errorf("presigning the signal URL: %w", err)
	}
	// Taken before signing and rounded down, so it is never later than the
	// URL's real expiry.
	expiresAt := e.clock().Add(req.ExpiresIn).UTC()
	early := !session.Expiry.IsZero() && session.Expiry.Before(expiresAt)
	if early {
		expiresAt = session.Expiry.UTC()
	}
	expiresAt = expiresAt.Truncate(time.Second)
	key := req.KeyPrefix + signalKeyInfix + id + signalKeyExpiry + expiresAt.Format(signalKeyExpiryLayout)
	url, err := e.store.PresignPut(ctx, session, req.Bucket, key, req.ExpiresIn)
	if err != nil {
		return handleResult{}, fmt.Errorf("presigning the signal URL: %w", err)
	}
	res := handleResult{ID: req.Bucket + "/" + key, Key: key, URL: url, ExpiresAt: expiresAt}
	if early {
		res.Warnings = append(res.Warnings, fmt.Sprintf("The signal URL expires at %s, when the credentials "+
			"that signed it expire, not after the requested %s. A presigned URL is bound to its signing session. "+
			"Sign with long-lived credentials for a longer window.",
			res.ExpiresAt.Format(time.RFC3339), req.ExpiresIn))
	}
	return res, nil
}

// DeleteHandle removes every version and delete marker under the key, so
// the bucket can be deleted afterwards. A missing bucket counts as done.
func (e *signalEngine) DeleteHandle(ctx context.Context, bucket, key string) error {
	versions, err := e.store.ListVersions(ctx, bucket, key)
	if err != nil {
		if signalErrorCode(err) == "NoSuchBucket" {
			return nil
		}
		return fmt.Errorf("listing signal versions under %q: %w", key, err)
	}
	for _, v := range versions {
		if err := e.store.DeleteVersion(ctx, bucket, key, v.VersionID); err != nil {
			return fmt.Errorf("deleting version %q of %q: %w", v.VersionID, key, err)
		}
	}
	return nil
}

// parseSignalHandleID splits a handle id "<bucket>/<key>" and reads the URL
// expiry recorded in the key's last segment.
func parseSignalHandleID(id string) (bucket, key string, expiresAt time.Time, err error) {
	bad := fmt.Errorf("%q is not a cfncompat_wait_condition_handle id "+
		"(<bucket>/<key_prefix>cfncompat/signals/<uuid>/until-<expiry>)", id)
	bucket, key, ok := strings.Cut(id, "/")
	i := strings.LastIndex(key, signalKeyInfix)
	if !ok || bucket == "" || i < 0 {
		return "", "", time.Time{}, bad
	}
	name, until, ok := strings.Cut(key[i+len(signalKeyInfix):], signalKeyExpiry)
	if !ok || name == "" {
		return "", "", time.Time{}, bad
	}
	expiresAt, perr := time.Parse(signalKeyExpiryLayout, until)
	if perr != nil {
		return "", "", time.Time{}, bad
	}
	return bucket, key, expiresAt, nil
}

// --- wait -------------------------------------------------------------------

type signalTarget struct {
	Type string
	ID   string
	// MinSuccessPercent applies to Auto Scaling groups only; 100 otherwise.
	MinSuccessPercent int64
}

type waitRequest struct {
	Bucket    string
	Key       string
	ExpiresAt time.Time
	Count     int64
	Timeout   time.Duration
	Target    *signalTarget
}

type signalRecord struct {
	Status   string `json:"Status"`
	Reason   string `json:"Reason"`
	Data     string `json:"Data"`
	UniqueID string `json:"UniqueId"`
}

type waitResult struct {
	Successes []signalRecord
	Failures  []signalRecord
	Required  int64
	Warnings  []string
}

// DataJSON renders CloudFormation's GetAtt Data shape, {"<UniqueId>":"<Data>"}.
func (r waitResult) DataJSON() string {
	m := make(map[string]string, len(r.Successes))
	for _, s := range r.Successes {
		m[s.UniqueID] = s.Data
	}
	b, _ := json.Marshal(m)
	return string(b)
}

// UniqueIDs lists the counted success signals in the order received.
func (r waitResult) UniqueIDs() []string {
	ids := make([]string, 0, len(r.Successes))
	for _, s := range r.Successes {
		ids = append(ids, s.UniqueID)
	}
	return ids
}

// requiredSuccesses is the smallest success count whose share of count,
// rounded half-up to a tenth of a percent, reaches pct. The CloudFormation
// comparison in RFCs/signals/lifecycle.md §3a supports Count as the
// denominator but did not test rounding boundaries.
func requiredSuccesses(count, pct int64) int64 {
	if pct >= 100 {
		return count
	}
	if pct <= 0 || count <= 0 {
		return 0
	}
	for k := int64(0); k <= count; k++ {
		tenths := (k*2000 + count) / (2 * count) // round(k*1000/count), half up
		if tenths >= pct*10 {
			return k
		}
	}
	return count
}

// Wait polls the handle key until enough SUCCESS signals arrive, a FAILURE
// makes success impossible, or the timeout passes.
func (e *signalEngine) Wait(ctx context.Context, req waitRequest) (waitResult, error) {
	start := e.clock()
	deadline := start.Add(req.Timeout)
	if req.ExpiresAt.Before(deadline) {
		return waitResult{}, fmt.Errorf("the handle's signal URL expires at %s, before this wait's timeout "+
			"ends at %s (now plus %s). Signals sent after the URL expires are refused by S3. Replace the "+
			"handle, signed with credentials that last longer, or shorten the timeout",
			req.ExpiresAt.UTC().Format(time.RFC3339), deadline.UTC().Format(time.RFC3339), req.Timeout)
	}

	required := req.Count
	if req.Target != nil && req.Target.Type == signalTargetASG {
		required = requiredSuccesses(req.Count, req.Target.MinSuccessPercent)
	}
	allowedFailures := req.Count - required
	res := waitResult{Required: required}

	notBefore, err := e.notBefore(ctx, req.Target, deadline)
	if err != nil {
		return res, err
	}

	seen := map[string]bool{}
	ids := map[string]bool{}
	delay := e.basePoll()
	for {
		versions, err := e.store.ListVersions(ctx, req.Bucket, req.Key)
		if err == nil {
			err = e.consume(ctx, req, versions, notBefore, allowedFailures, seen, ids, &res)
		}
		if err != nil {
			if signalFatal(err) {
				return res, fmt.Errorf("reading signals from s3://%s/%s: %w", req.Bucket, req.Key, err)
			}
			tflog.Warn(ctx, "cfncompat_wait_condition: reading signals failed, retrying", map[string]any{"error": err.Error()})
			delay = min(delay*2, signalMaxErrorBackoff)
		} else {
			delay = e.basePoll()
			if int64(len(res.Successes)) >= required {
				return res, nil
			}
			if int64(len(res.Failures)) > allowedFailures {
				return res, signalFailureError(req, res)
			}
		}

		if !e.clock().Before(deadline) {
			return res, fmt.Errorf("received %d of %d required success signals within the timeout of %s. "+
				"Check that the target ran cfn-signal and can reach S3 (a NAT gateway or an S3 gateway endpoint)%s",
				len(res.Successes), required, req.Timeout, signalWarningSuffix(res.Warnings))
		}
		select {
		case <-ctx.Done():
			return res, fmt.Errorf("interrupted after %d of %d required success signals: %w", len(res.Successes), required, ctx.Err())
		case <-time.After(jitter(delay)):
		}
	}
}

// consume reads new versions oldest first, applies first-wins per UniqueId,
// and stops at the first signal that decides the wait, so arrival order, not
// poll timing, decides between a FAILURE and the last needed SUCCESS.
func (e *signalEngine) consume(ctx context.Context, req waitRequest, versions []signalObjectVersion,
	notBefore time.Time, allowedFailures int64, seen, ids map[string]bool, res *waitResult) error {
	// S3 lists newest first; reversing keeps arrival order for equal timestamps.
	ordered := make([]signalObjectVersion, 0, len(versions))
	for i := len(versions) - 1; i >= 0; i-- {
		ordered = append(ordered, versions[i])
	}
	sort.SliceStable(ordered, func(i, j int) bool { return ordered[i].LastModified.Before(ordered[j].LastModified) })

	for _, v := range ordered {
		if int64(len(res.Successes)) >= res.Required || int64(len(res.Failures)) > allowedFailures {
			return nil
		}
		if v.DeleteMarker || seen[v.VersionID] || v.LastModified.Before(notBefore) {
			continue
		}
		if v.Size > signalBodyMaxBytes {
			seen[v.VersionID] = true
			res.Warnings = append(res.Warnings, fmt.Sprintf("ignored signal version %s: %d bytes is over the %d-byte limit",
				v.VersionID, v.Size, signalBodyMaxBytes))
			continue
		}
		body, err := e.store.GetVersion(ctx, req.Bucket, req.Key, v.VersionID, signalBodyMaxBytes)
		if err != nil {
			return err
		}
		seen[v.VersionID] = true
		rec, perr := parseSignal(body)
		if perr != nil {
			res.Warnings = append(res.Warnings, fmt.Sprintf("ignored signal version %s: %s", v.VersionID, perr))
			continue
		}
		if ids[rec.UniqueID] {
			tflog.Debug(ctx, "cfncompat_wait_condition: ignoring retransmitted signal", map[string]any{"unique_id": rec.UniqueID})
			continue
		}
		ids[rec.UniqueID] = true
		tflog.Info(ctx, "cfncompat_wait_condition: signal received", map[string]any{"status": rec.Status, "unique_id": rec.UniqueID})
		if rec.Status == "SUCCESS" {
			res.Successes = append(res.Successes, rec)
		} else {
			res.Failures = append(res.Failures, rec)
		}
	}
	return nil
}

func parseSignal(body []byte) (signalRecord, error) {
	if len(body) > signalBodyMaxBytes {
		return signalRecord{}, fmt.Errorf("over the %d-byte limit", signalBodyMaxBytes)
	}
	var rec signalRecord
	dec := json.NewDecoder(bytes.NewReader(body))
	if err := dec.Decode(&rec); err != nil {
		return signalRecord{}, fmt.Errorf("not a wait-condition signal JSON object: %w", err)
	}
	if rec.Status != "SUCCESS" && rec.Status != "FAILURE" {
		return signalRecord{}, fmt.Errorf("signal Status %q is neither SUCCESS nor FAILURE", rec.Status)
	}
	// SignalResource's UniqueId constraint: 1-64 characters.
	if n := len([]rune(rec.UniqueID)); n < 1 || n > 64 {
		return signalRecord{}, fmt.Errorf("signal UniqueId %q is not 1-64 characters", rec.UniqueID)
	}
	return rec, nil
}

func signalFailureError(req waitRequest, res waitResult) error {
	var parts []string
	for _, f := range res.Failures {
		reason := f.Reason
		if reason == "" {
			reason = "no reason given"
		}
		parts = append(parts, fmt.Sprintf("%s: %s", f.UniqueID, reason))
	}
	msg := fmt.Sprintf("received FAILURE signal(s) (%s); %d of %d required successes so far",
		strings.Join(parts, "; "), len(res.Successes), res.Required)
	if req.Target != nil {
		msg += fmt.Sprintf(". The target %s %s is left in place, because Terraform has no rollback: "+
			"fix it and replace it (terraform apply -replace=<its address>); signals it already sent "+
			"still count until it is replaced", req.Target.Type, req.Target.ID)
	}
	return errors.New(msg)
}

func signalWarningSuffix(w []string) string {
	if len(w) == 0 {
		return ""
	}
	return ". Also: " + strings.Join(w, "; ")
}

// notBefore is the target's launch or creation time, or zero without a target.
func (e *signalEngine) notBefore(ctx context.Context, t *signalTarget, deadline time.Time) (time.Time, error) {
	if t == nil {
		return time.Time{}, nil
	}
	window := e.lookupWindow
	if window <= 0 {
		window = signalTargetLookupWindow
	}
	interval := e.lookupInterval
	if interval <= 0 {
		interval = 5 * time.Second
	}
	stop := e.clock().Add(window)
	if deadline.Before(stop) {
		stop = deadline
	}
	for {
		var ts time.Time
		var err error
		switch t.Type {
		case signalTargetEC2Instance:
			ts, err = e.targets.InstanceLaunchTime(ctx, t.ID)
		case signalTargetASG:
			ts, err = e.targets.GroupCreatedTime(ctx, t.ID)
		default:
			return time.Time{}, fmt.Errorf("unsupported target type %q", t.Type)
		}
		if err == nil {
			return ts.Truncate(time.Second), nil
		}
		if !errors.Is(err, errSignalTargetNotFound) || !e.clock().Before(stop) {
			return time.Time{}, fmt.Errorf("resolving %s %s: %w", t.Type, t.ID, err)
		}
		select {
		case <-ctx.Done():
			return time.Time{}, ctx.Err()
		case <-time.After(interval):
		}
	}
}

var errSignalTargetNotFound = errors.New("not found")

func (e *signalEngine) basePoll() time.Duration {
	if e.pollInterval > 0 {
		return e.pollInterval
	}
	return signalDefaultPollInterval
}

func jitter(d time.Duration) time.Duration {
	if j := int64(d) / 5; j > 0 {
		return d + time.Duration(mathrand.Int63n(j)) //nolint:gosec // non-cryptographic jitter
	}
	return d
}

func signalErrorCode(err error) string {
	var apiErr smithy.APIError
	if errors.As(err, &apiErr) {
		return apiErr.ErrorCode()
	}
	return ""
}

// signalFatal reports errors that retrying cannot fix.
func signalFatal(err error) bool {
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return true
	}
	switch signalErrorCode(err) {
	case "AccessDenied", "NoSuchBucket", "InvalidAccessKeyId", "SignatureDoesNotMatch", "ExpiredToken", "AllAccessDisabled":
		return true
	}
	return false
}

// --- AWS implementations ----------------------------------------------------

type s3SignalStore struct {
	client      *s3.Client
	credentials aws.CredentialsProvider
}

func newS3SignalStore(client *s3.Client, creds aws.CredentialsProvider) *s3SignalStore {
	return &s3SignalStore{client: client, credentials: creds}
}

func (s *s3SignalStore) BucketVersioning(ctx context.Context, bucket string) (string, error) {
	out, err := s.client.GetBucketVersioning(ctx, &s3.GetBucketVersioningInput{Bucket: aws.String(bucket)})
	if err != nil {
		return "", err
	}
	return string(out.Status), nil
}

// SigningSession retrieves one credential set, so the expiry it reports is
// that of the session every URL signed with it is bound to.
func (s *s3SignalStore) SigningSession(ctx context.Context) (signalSession, error) {
	if s.credentials == nil {
		return signalSession{}, errors.New("no AWS credentials configured")
	}
	creds, err := s.credentials.Retrieve(ctx)
	if err != nil {
		return signalSession{}, fmt.Errorf("retrieving credentials: %w", err)
	}
	sess := signalSession{Credentials: creds}
	if creds.CanExpire {
		sess.Expiry = creds.Expires
	}
	return sess, nil
}

// PresignPut leaves Content-Type unsigned: cfn-signal sends an empty one.
func (s *s3SignalStore) PresignPut(ctx context.Context, session signalSession, bucket, key string, expires time.Duration) (string, error) {
	pc := s3.NewPresignClient(s.client, func(o *s3.PresignOptions) {
		o.Expires = expires
		o.ClientOptions = append(o.ClientOptions, func(co *s3.Options) {
			co.Credentials = credentials.StaticCredentialsProvider{Value: session.Credentials}
		})
	})
	req, err := pc.PresignPutObject(ctx, &s3.PutObjectInput{Bucket: aws.String(bucket), Key: aws.String(key)})
	if err != nil {
		return "", err
	}
	return req.URL, nil
}

func (s *s3SignalStore) ListVersions(ctx context.Context, bucket, key string) ([]signalObjectVersion, error) {
	var out []signalObjectVersion
	p := s3.NewListObjectVersionsPaginator(s.client, &s3.ListObjectVersionsInput{Bucket: aws.String(bucket), Prefix: aws.String(key)})
	for p.HasMorePages() {
		page, err := p.NextPage(ctx)
		if err != nil {
			return nil, err
		}
		for _, v := range page.Versions {
			if aws.ToString(v.Key) == key {
				out = append(out, signalObjectVersion{VersionID: aws.ToString(v.VersionId), LastModified: aws.ToTime(v.LastModified), Size: aws.ToInt64(v.Size)})
			}
		}
		for _, d := range page.DeleteMarkers {
			if aws.ToString(d.Key) == key {
				out = append(out, signalObjectVersion{VersionID: aws.ToString(d.VersionId), LastModified: aws.ToTime(d.LastModified), DeleteMarker: true})
			}
		}
	}
	return out, nil
}

func (s *s3SignalStore) GetVersion(ctx context.Context, bucket, key, versionID string, maxBytes int64) ([]byte, error) {
	out, err := s.client.GetObject(ctx, &s3.GetObjectInput{Bucket: aws.String(bucket), Key: aws.String(key), VersionId: aws.String(versionID)})
	if err != nil {
		return nil, err
	}
	defer out.Body.Close()
	return io.ReadAll(io.LimitReader(out.Body, maxBytes+1))
}

func (s *s3SignalStore) DeleteVersion(ctx context.Context, bucket, key, versionID string) error {
	_, err := s.client.DeleteObject(ctx, &s3.DeleteObjectInput{Bucket: aws.String(bucket), Key: aws.String(key), VersionId: aws.String(versionID)})
	return err
}

type awsSignalTargets struct {
	ec2 *ec2.Client
	asg *autoscaling.Client
}

func (a *awsSignalTargets) InstanceLaunchTime(ctx context.Context, id string) (time.Time, error) {
	out, err := a.ec2.DescribeInstances(ctx, &ec2.DescribeInstancesInput{InstanceIds: []string{id}})
	if err != nil {
		if signalErrorCode(err) == "InvalidInstanceID.NotFound" {
			return time.Time{}, fmt.Errorf("instance %s: %w", id, errSignalTargetNotFound)
		}
		return time.Time{}, err
	}
	for _, r := range out.Reservations {
		for _, i := range r.Instances {
			if i.LaunchTime != nil {
				return *i.LaunchTime, nil
			}
		}
	}
	return time.Time{}, fmt.Errorf("instance %s: %w", id, errSignalTargetNotFound)
}

func (a *awsSignalTargets) GroupCreatedTime(ctx context.Context, name string) (time.Time, error) {
	out, err := a.asg.DescribeAutoScalingGroups(ctx, &autoscaling.DescribeAutoScalingGroupsInput{AutoScalingGroupNames: []string{name}})
	if err != nil {
		return time.Time{}, err
	}
	for _, g := range out.AutoScalingGroups {
		if g.CreatedTime != nil {
			return *g.CreatedTime, nil
		}
	}
	return time.Time{}, fmt.Errorf("group %s: %w", name, errSignalTargetNotFound)
}
