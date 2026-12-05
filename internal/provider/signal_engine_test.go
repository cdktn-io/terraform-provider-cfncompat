// Copyright (c) 2026 cdktn-io
// SPDX-License-Identifier: MPL-2.0

package provider

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/aws/smithy-go"
)

// fakeSignalStore keeps versions per key in arrival order and lists them
// newest first, as S3 does.
type fakeSignalStore struct {
	mu         sync.Mutex
	versioning string
	versions   map[string][]signalObjectVersion
	bodies     map[string][]byte
	clock      func() time.Time
	seq        int

	listErrs   []error // returned by successive ListVersions calls, then nil
	listCalls  int
	getCalls   int
	deleted    []string
	credsExpy  time.Time
	presignErr error
	onList     func(n int) // called before each ListVersions, outside the lock
}

func newFakeSignalStore() *fakeSignalStore {
	return &fakeSignalStore{versioning: "Enabled", versions: map[string][]signalObjectVersion{}, bodies: map[string][]byte{}}
}

func (f *fakeSignalStore) now() time.Time {
	if f.clock != nil {
		return f.clock()
	}
	return time.Now()
}

func (f *fakeSignalStore) put(key string, body []byte, at time.Time) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.seq++
	id := fmt.Sprintf("v%03d", f.seq)
	f.versions[key] = append(f.versions[key], signalObjectVersion{VersionID: id, LastModified: at, Size: int64(len(body))})
	f.bodies[id] = body
}

func (f *fakeSignalStore) signal(key, status, id, data string, at time.Time) {
	b, _ := json.Marshal(signalRecord{Status: status, UniqueID: id, Data: data, Reason: "r-" + id})
	f.put(key, b, at)
}

func (f *fakeSignalStore) deleteMarker(key string, at time.Time) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.seq++
	f.versions[key] = append(f.versions[key], signalObjectVersion{VersionID: fmt.Sprintf("dm%03d", f.seq), LastModified: at, DeleteMarker: true})
}

func (f *fakeSignalStore) BucketVersioning(context.Context, string) (string, error) {
	return f.versioning, nil
}

func (f *fakeSignalStore) SigningSession(context.Context) (signalSession, error) {
	return signalSession{Expiry: f.credsExpy}, nil
}

func (f *fakeSignalStore) PresignPut(_ context.Context, _ signalSession, bucket, key string, expires time.Duration) (string, error) {
	if f.presignErr != nil {
		return "", f.presignErr
	}
	return fmt.Sprintf("https://%s.s3.amazonaws.com/%s?X-Amz-Date=%s&X-Amz-Expires=%d", bucket, key,
		f.now().UTC().Format(signalKeyExpiryLayout), int(expires.Seconds())), nil
}

func (f *fakeSignalStore) ListVersions(_ context.Context, _, key string) ([]signalObjectVersion, error) {
	f.mu.Lock()
	f.listCalls++
	n := f.listCalls
	hook := f.onList
	f.mu.Unlock()
	if hook != nil {
		hook(n)
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if len(f.listErrs) > 0 {
		err := f.listErrs[0]
		f.listErrs = f.listErrs[1:]
		if err != nil {
			return nil, err
		}
	}
	vs := f.versions[key]
	out := make([]signalObjectVersion, 0, len(vs))
	for i := len(vs) - 1; i >= 0; i-- {
		out = append(out, vs[i])
	}
	return out, nil
}

func (f *fakeSignalStore) GetVersion(_ context.Context, _, _, versionID string, maxBytes int64) ([]byte, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.getCalls++
	b := f.bodies[versionID]
	if int64(len(b)) > maxBytes+1 {
		b = b[:maxBytes+1]
	}
	return b, nil
}

func (f *fakeSignalStore) DeleteVersion(_ context.Context, _, key, versionID string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.deleted = append(f.deleted, versionID)
	vs := f.versions[key]
	for i, v := range vs {
		if v.VersionID == versionID {
			f.versions[key] = append(vs[:i], vs[i+1:]...)
			break
		}
	}
	return nil
}

type fakeSignalTargets struct {
	launch    map[string]time.Time
	created   map[string]time.Time
	notFoundN int // first N lookups report not found
	lookups   int
}

func (f *fakeSignalTargets) InstanceLaunchTime(_ context.Context, id string) (time.Time, error) {
	f.lookups++
	if f.lookups <= f.notFoundN {
		return time.Time{}, errSignalTargetNotFound
	}
	t, ok := f.launch[id]
	if !ok {
		return time.Time{}, errSignalTargetNotFound
	}
	return t, nil
}

func (f *fakeSignalTargets) GroupCreatedTime(_ context.Context, name string) (time.Time, error) {
	f.lookups++
	t, ok := f.created[name]
	if !ok {
		return time.Time{}, errSignalTargetNotFound
	}
	return t, nil
}

const testKey = "MyStack/cfncompat/signals/abc/until-20991231T000000Z"

func testSignalEngine(store *fakeSignalStore, targets *fakeSignalTargets) *signalEngine {
	if targets == nil {
		targets = &fakeSignalTargets{}
	}
	e := newSignalEngine(store, targets)
	e.pollInterval = time.Millisecond
	e.lookupInterval = time.Millisecond
	return e
}

func baseWait(count int64, timeout time.Duration) waitRequest {
	return waitRequest{Bucket: "b", Key: testKey, ExpiresAt: time.Now().Add(24 * time.Hour), Count: count, Timeout: timeout}
}

type signalAPIErr struct{ code string }

func (e signalAPIErr) Error() string                 { return e.code }
func (e signalAPIErr) ErrorCode() string             { return e.code }
func (e signalAPIErr) ErrorMessage() string          { return e.code }
func (e signalAPIErr) ErrorFault() smithy.ErrorFault { return smithy.FaultClient }

func TestRequiredSuccesses(t *testing.T) {
	cases := []struct{ count, pct, want int64 }{
		{5, 50, 3},       // the CreationPolicy docs' example
		{5, 100, 5},      // default
		{5, 0, 0},        // nothing required
		{1, 1, 1},        // any share above zero needs one
		{4, 75, 3},       // exact share
		{3, 67, 3},       // 2/3 = 66.7% < 67%
		{3, 66, 2},       // 66.7% >= 66%
		{3, 33, 1},       // 33.3% >= 33%
		{2001, 50, 1000}, // 49.975% rounds to 50.0%; the ceiling reading would say 1001
		{1000, 99, 990},
		{7, 100, 7},
	}
	for _, c := range cases {
		if got := requiredSuccesses(c.count, c.pct); got != c.want {
			t.Errorf("requiredSuccesses(%d, %d) = %d, want %d", c.count, c.pct, got, c.want)
		}
	}
}

func TestSignalWaitSingleSuccess(t *testing.T) {
	store := newFakeSignalStore()
	store.signal(testKey, "SUCCESS", "i-1", "hello", time.Now())
	res, err := testSignalEngine(store, nil).Wait(context.Background(), baseWait(1, time.Second))
	if err != nil {
		t.Fatal(err)
	}
	if got := res.DataJSON(); got != `{"i-1":"hello"}` {
		t.Errorf("data = %s", got)
	}
	if ids := res.UniqueIDs(); len(ids) != 1 || ids[0] != "i-1" {
		t.Errorf("ids = %v", ids)
	}
}

func TestSignalWaitFirstWinsDedupe(t *testing.T) {
	store := newFakeSignalStore()
	t0 := time.Now()
	store.signal(testKey, "SUCCESS", "a", "first", t0)
	store.signal(testKey, "SUCCESS", "a", "second", t0.Add(time.Second)) // retransmission
	store.signal(testKey, "FAILURE", "a", "", t0.Add(2*time.Second))     // retransmission too
	store.signal(testKey, "SUCCESS", "b", "b", t0.Add(3*time.Second))
	res, err := testSignalEngine(store, nil).Wait(context.Background(), baseWait(2, time.Second))
	if err != nil {
		t.Fatal(err)
	}
	if got := res.DataJSON(); got != `{"a":"first","b":"b"}` {
		t.Errorf("data = %s", got)
	}
	if len(res.Failures) != 0 {
		t.Errorf("a retransmitted FAILURE was counted: %+v", res.Failures)
	}
}

func TestSignalWaitDedupeSameSecondKeepsArrivalOrder(t *testing.T) {
	store := newFakeSignalStore()
	t0 := time.Now().Truncate(time.Second)
	store.signal(testKey, "SUCCESS", "a", "first", t0)
	store.signal(testKey, "FAILURE", "a", "", t0)
	res, err := testSignalEngine(store, nil).Wait(context.Background(), baseWait(1, time.Second))
	if err != nil {
		t.Fatalf("the earlier SUCCESS should win within one second: %v", err)
	}
	if res.DataJSON() != `{"a":"first"}` {
		t.Errorf("data = %s", res.DataJSON())
	}
}

func TestSignalWaitFailureShortCircuits(t *testing.T) {
	store := newFakeSignalStore()
	store.signal(testKey, "SUCCESS", "a", "", time.Now())
	store.signal(testKey, "FAILURE", "b", "", time.Now())
	start := time.Now()
	_, err := testSignalEngine(store, nil).Wait(context.Background(), baseWait(3, time.Minute))
	if err == nil || !strings.Contains(err.Error(), "FAILURE") || !strings.Contains(err.Error(), "b: r-b") {
		t.Fatalf("err = %v", err)
	}
	if time.Since(start) > 5*time.Second {
		t.Errorf("the FAILURE did not end the wait at once")
	}
}

func TestSignalWaitFailureNamesTarget(t *testing.T) {
	store := newFakeSignalStore()
	store.signal(testKey, "FAILURE", "i-1", "", time.Now())
	req := baseWait(1, time.Minute)
	req.Target = &signalTarget{Type: signalTargetEC2Instance, ID: "i-1", MinSuccessPercent: 100}
	targets := &fakeSignalTargets{launch: map[string]time.Time{"i-1": time.Now().Add(-time.Minute)}}
	_, err := testSignalEngine(store, targets).Wait(context.Background(), req)
	if err == nil || !strings.Contains(err.Error(), "AWS::EC2::Instance i-1 is left in place") || !strings.Contains(err.Error(), "-replace") {
		t.Fatalf("err = %v", err)
	}
}

func TestSignalWaitPercentageToleratesFailures(t *testing.T) {
	asg := &fakeSignalTargets{created: map[string]time.Time{"g": time.Now().Add(-time.Hour)}}
	target := &signalTarget{Type: signalTargetASG, ID: "g", MinSuccessPercent: 50}

	t.Run("two failures of five still allow three successes", func(t *testing.T) {
		store := newFakeSignalStore()
		now := time.Now()
		store.signal(testKey, "FAILURE", "i-1", "", now)
		store.signal(testKey, "FAILURE", "i-2", "", now.Add(time.Second))
		store.signal(testKey, "SUCCESS", "i-3", "", now.Add(2*time.Second))
		store.signal(testKey, "SUCCESS", "i-4", "", now.Add(3*time.Second))
		store.signal(testKey, "SUCCESS", "i-5", "", now.Add(4*time.Second))
		req := baseWait(5, time.Second)
		req.Target = target
		res, err := testSignalEngine(store, asg).Wait(context.Background(), req)
		if err != nil {
			t.Fatal(err)
		}
		if res.Required != 3 || len(res.Successes) != 3 || len(res.Failures) != 2 {
			t.Errorf("res = %+v", res)
		}
	})
	t.Run("a third failure makes three successes impossible", func(t *testing.T) {
		store := newFakeSignalStore()
		now := time.Now()
		for i := 1; i <= 3; i++ {
			store.signal(testKey, "FAILURE", fmt.Sprintf("i-%d", i), "", now.Add(time.Duration(i)*time.Second))
		}
		req := baseWait(5, time.Minute)
		req.Target = target
		_, err := testSignalEngine(store, asg).Wait(context.Background(), req)
		if err == nil || !strings.Contains(err.Error(), "0 of 3 required successes") {
			t.Fatalf("err = %v", err)
		}
	})
	t.Run("zero percent completes with no signal", func(t *testing.T) {
		req := baseWait(2, time.Second)
		req.Target = &signalTarget{Type: signalTargetASG, ID: "g", MinSuccessPercent: 0}
		res, err := testSignalEngine(newFakeSignalStore(), asg).Wait(context.Background(), req)
		if err != nil || res.Required != 0 {
			t.Fatalf("res = %+v err = %v", res, err)
		}
	})
	t.Run("percentage is ignored for an instance target", func(t *testing.T) {
		store := newFakeSignalStore()
		store.signal(testKey, "SUCCESS", "x", "", time.Now())
		req := baseWait(2, 50*time.Millisecond)
		req.Target = &signalTarget{Type: signalTargetEC2Instance, ID: "i-1", MinSuccessPercent: 50}
		targets := &fakeSignalTargets{launch: map[string]time.Time{"i-1": time.Now().Add(-time.Minute)}}
		_, err := testSignalEngine(store, targets).Wait(context.Background(), req)
		if err == nil || !strings.Contains(err.Error(), "1 of 2 required") {
			t.Fatalf("err = %v", err)
		}
	})
}

func TestSignalWaitTimeout(t *testing.T) {
	store := newFakeSignalStore()
	store.signal(testKey, "SUCCESS", "a", "", time.Now())
	_, err := testSignalEngine(store, nil).Wait(context.Background(), baseWait(2, 30*time.Millisecond))
	if err == nil || !strings.Contains(err.Error(), "received 1 of 2 required success signals") || !strings.Contains(err.Error(), "reach S3") {
		t.Fatalf("err = %v", err)
	}
}

func TestSignalWaitSignalArrivesWhilePolling(t *testing.T) {
	store := newFakeSignalStore()
	store.onList = func(n int) {
		if n == 3 {
			store.signal(testKey, "SUCCESS", "late", "", time.Now())
		}
	}
	res, err := testSignalEngine(store, nil).Wait(context.Background(), baseWait(1, 5*time.Second))
	if err != nil || len(res.Successes) != 1 {
		t.Fatalf("res = %+v err = %v", res, err)
	}
	if store.getCalls != 1 {
		t.Errorf("GetVersion called %d times, want 1 (each version is read once)", store.getCalls)
	}
}

func TestSignalWaitNotBeforeFilter(t *testing.T) {
	launch := time.Now().Add(-10 * time.Minute)
	store := newFakeSignalStore()
	store.signal(testKey, "FAILURE", "old", "", launch.Add(-time.Minute)) // from a previous target
	store.signal(testKey, "SUCCESS", "i-new", "", launch.Add(time.Minute))
	targets := &fakeSignalTargets{launch: map[string]time.Time{"i-new": launch}, notFoundN: 2}
	req := baseWait(1, 5*time.Second)
	req.Target = &signalTarget{Type: signalTargetEC2Instance, ID: "i-new", MinSuccessPercent: 100}
	res, err := testSignalEngine(store, targets).Wait(context.Background(), req)
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Failures) != 0 || res.DataJSON() != `{"i-new":""}` {
		t.Errorf("res = %+v", res)
	}
	if targets.lookups != 3 {
		t.Errorf("lookups = %d, want 3 (two not-found retries)", targets.lookups)
	}
}

func TestSignalWaitAutoScalingNotBefore(t *testing.T) {
	created := time.Now().Add(-time.Hour)
	store := newFakeSignalStore()
	store.signal(testKey, "SUCCESS", "stale", "", created.Add(-time.Second))
	store.signal(testKey, "SUCCESS", "i-1", "", created.Add(time.Minute))
	req := baseWait(2, 50*time.Millisecond)
	req.Target = &signalTarget{Type: signalTargetASG, ID: "g", MinSuccessPercent: 100}
	_, err := testSignalEngine(store, &fakeSignalTargets{created: map[string]time.Time{"g": created}}).Wait(context.Background(), req)
	if err == nil || !strings.Contains(err.Error(), "received 1 of 2") {
		t.Fatalf("the signal stored before the group's creation counted: %v", err)
	}
}

func TestSignalWaitTargetNeverFound(t *testing.T) {
	e := testSignalEngine(newFakeSignalStore(), &fakeSignalTargets{})
	e.lookupWindow = 20 * time.Millisecond
	req := baseWait(1, time.Minute)
	req.Target = &signalTarget{Type: signalTargetEC2Instance, ID: "i-gone", MinSuccessPercent: 100}
	_, err := e.Wait(context.Background(), req)
	if err == nil || !strings.Contains(err.Error(), "resolving AWS::EC2::Instance i-gone") {
		t.Fatalf("err = %v", err)
	}
}

func TestSignalWaitOversizeAndMalformedIgnored(t *testing.T) {
	store := newFakeSignalStore()
	big := `{"Status":"SUCCESS","UniqueId":"big","Data":"` + strings.Repeat("x", signalBodyMaxBytes) + `"}`
	store.put(testKey, []byte(big), time.Now())
	store.put(testKey, []byte("not json"), time.Now())
	store.put(testKey, []byte(`{"Status":"MAYBE","UniqueId":"m"}`), time.Now())
	store.signal(testKey, "SUCCESS", "ok", "", time.Now())
	res, err := testSignalEngine(store, nil).Wait(context.Background(), baseWait(1, time.Second))
	if err != nil {
		t.Fatal(err)
	}
	if res.DataJSON() != `{"ok":""}` || len(res.Warnings) != 3 {
		t.Errorf("res = %+v", res)
	}
	if !strings.Contains(res.Warnings[0], "over the 4096-byte limit") {
		t.Errorf("warnings = %v", res.Warnings)
	}
}

func TestSignalWaitOversizeBodyRejectedEvenIfListedSmall(t *testing.T) {
	// A listing that under-reports Size must not let a large body through.
	body := []byte(`{"Status":"SUCCESS","UniqueId":"big","Data":"` + strings.Repeat("x", signalBodyMaxBytes) + `"}`)
	if _, err := parseSignal(body); err == nil || !strings.Contains(err.Error(), "4096") {
		t.Fatalf("err = %v", err)
	}
}

func TestSignalWaitTimeoutIncludesIgnoredSignals(t *testing.T) {
	store := newFakeSignalStore()
	store.put(testKey, []byte("garbage"), time.Now())
	_, err := testSignalEngine(store, nil).Wait(context.Background(), baseWait(1, 20*time.Millisecond))
	if err == nil || !strings.Contains(err.Error(), "not a wait-condition signal") {
		t.Fatalf("err = %v", err)
	}
}

func TestSignalWaitURLExpiryPrecheck(t *testing.T) {
	now := time.Date(2026, 12, 5, 10, 0, 0, 0, time.UTC)
	store := newFakeSignalStore()
	e := testSignalEngine(store, nil)
	e.now = func() time.Time { return now }
	req := baseWait(1, 2*time.Hour)
	req.ExpiresAt = now.Add(time.Hour)
	_, err := e.Wait(context.Background(), req)
	if err == nil {
		t.Fatal("want an error")
	}
	for _, s := range []string{"2026-12-05T11:00:00Z", "2026-12-05T12:00:00Z", "2h0m0s"} {
		if !strings.Contains(err.Error(), s) {
			t.Errorf("error %q does not contain %q", err, s)
		}
	}
	if store.listCalls != 0 {
		t.Errorf("polled %d times before refusing", store.listCalls)
	}
}

func TestSignalWaitRetriesTransientErrorsAndFailsOnFatal(t *testing.T) {
	t.Run("transient", func(t *testing.T) {
		store := newFakeSignalStore()
		store.listErrs = []error{signalAPIErr{"SlowDown"}, signalAPIErr{"InternalError"}}
		store.signal(testKey, "SUCCESS", "a", "", time.Now())
		e := testSignalEngine(store, nil)
		if _, err := e.Wait(context.Background(), baseWait(1, 5*time.Second)); err != nil {
			t.Fatal(err)
		}
		if store.listCalls != 3 {
			t.Errorf("listCalls = %d, want 3", store.listCalls)
		}
	})
	for _, code := range []string{"AccessDenied", "NoSuchBucket"} {
		t.Run(code, func(t *testing.T) {
			store := newFakeSignalStore()
			store.listErrs = []error{signalAPIErr{code}}
			_, err := testSignalEngine(store, nil).Wait(context.Background(), baseWait(1, time.Minute))
			if err == nil || !strings.Contains(err.Error(), code) || store.listCalls != 1 {
				t.Fatalf("err = %v, listCalls = %d", err, store.listCalls)
			}
		})
	}
}

func TestSignalWaitContextCancellation(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	store := newFakeSignalStore()
	store.onList = func(n int) {
		if n == 2 {
			cancel()
		}
	}
	e := testSignalEngine(store, nil)
	e.pollInterval = 50 * time.Millisecond
	_, err := e.Wait(ctx, baseWait(1, time.Minute))
	if !errors.Is(err, context.Canceled) || !strings.Contains(err.Error(), "interrupted after 0 of 1") {
		t.Fatalf("err = %v", err)
	}
}

func TestSignalCreateHandle(t *testing.T) {
	t.Run("versioned bucket", func(t *testing.T) {
		store := newFakeSignalStore()
		res, err := testSignalEngine(store, nil).CreateHandle(context.Background(), handleRequest{Bucket: "b", KeyPrefix: "Stack/Web/", ExpiresIn: time.Hour})
		if err != nil {
			t.Fatal(err)
		}
		if !strings.HasPrefix(res.Key, "Stack/Web/cfncompat/signals/") || res.ID != "b/"+res.Key || !strings.Contains(res.URL, res.Key) {
			t.Errorf("res = %+v", res)
		}
		if !strings.HasSuffix(res.Key, "/until-"+res.ExpiresAt.Format(signalKeyExpiryLayout)) {
			t.Errorf("key %q does not record expires_at %s", res.Key, res.ExpiresAt)
		}
		if _, _, exp, err := parseSignalHandleID(res.ID); err != nil || !exp.Equal(res.ExpiresAt) {
			t.Errorf("the handle id gives expiry %s (%v), want %s", exp, err, res.ExpiresAt)
		}
		if d := time.Until(res.ExpiresAt); d < 59*time.Minute || d > time.Hour {
			t.Errorf("expires in %s, want about an hour", d)
		}
		if len(res.Warnings) != 0 {
			t.Errorf("warnings = %v", res.Warnings)
		}
	})
	t.Run("expiry capped by signing credentials", func(t *testing.T) {
		store := newFakeSignalStore()
		store.credsExpy = time.Now().Add(30 * time.Minute)
		res, err := testSignalEngine(store, nil).CreateHandle(context.Background(), handleRequest{Bucket: "b", ExpiresIn: signalMaxPresign})
		if err != nil {
			t.Fatal(err)
		}
		if !res.ExpiresAt.Equal(store.credsExpy.UTC().Truncate(time.Second)) || len(res.Warnings) != 1 {
			t.Errorf("res = %+v", res)
		}
		if _, _, exp, _ := parseSignalHandleID(res.ID); !exp.Equal(res.ExpiresAt) {
			t.Errorf("the handle id gives expiry %s, want the credentials' %s", exp, res.ExpiresAt)
		}
	})
	for _, status := range []string{"Suspended", ""} {
		t.Run("versioning "+status, func(t *testing.T) {
			store := newFakeSignalStore()
			store.versioning = status
			_, err := testSignalEngine(store, nil).CreateHandle(context.Background(), handleRequest{Bucket: "b", ExpiresIn: time.Hour})
			if err == nil || !strings.Contains(err.Error(), `bucket "b" has versioning`) || !strings.Contains(err.Error(), "Enabled") {
				t.Fatalf("err = %v", err)
			}
		})
	}
	t.Run("no bucket", func(t *testing.T) {
		_, err := testSignalEngine(newFakeSignalStore(), nil).CreateHandle(context.Background(), handleRequest{ExpiresIn: time.Hour})
		if err == nil || !strings.Contains(err.Error(), "signal_bucket") {
			t.Fatalf("err = %v", err)
		}
	})
}

func TestSignalDeleteHandlePurgesVersionsAndMarkers(t *testing.T) {
	store := newFakeSignalStore()
	store.signal(testKey, "SUCCESS", "a", "", time.Now())
	store.signal(testKey, "SUCCESS", "b", "", time.Now())
	store.deleteMarker(testKey, time.Now())
	store.signal("other/cfncompat/signals/x", "SUCCESS", "c", "", time.Now())
	if err := testSignalEngine(store, nil).DeleteHandle(context.Background(), "b", testKey); err != nil {
		t.Fatal(err)
	}
	if len(store.versions[testKey]) != 0 || len(store.deleted) != 3 {
		t.Errorf("left %+v, deleted %v", store.versions[testKey], store.deleted)
	}
	if len(store.versions["other/cfncompat/signals/x"]) != 1 {
		t.Error("deleted another handle's signal")
	}
}

func TestSignalDeleteHandleMissingBucket(t *testing.T) {
	store := newFakeSignalStore()
	store.listErrs = []error{signalAPIErr{"NoSuchBucket"}}
	if err := testSignalEngine(store, nil).DeleteHandle(context.Background(), "b", testKey); err != nil {
		t.Fatalf("a missing bucket should count as deleted: %v", err)
	}
}

func TestParseSignalHandleID(t *testing.T) {
	b, k, exp, err := parseSignalHandleID("bucket/Stack/cfncompat/signals/u/until-20261205T103000Z")
	if err != nil || b != "bucket" || k != "Stack/cfncompat/signals/u/until-20261205T103000Z" ||
		!exp.Equal(time.Date(2026, 12, 5, 10, 30, 0, 0, time.UTC)) {
		t.Errorf("got %q %q %s %v", b, k, exp, err)
	}
	for _, bad := range []string{"", "bucket", "/cfncompat/signals/u/until-20261205T103000Z", "bucket/other/key",
		"bucket/Stack/cfncompat/signals/u", "bucket/Stack/cfncompat/signals/u/until-tomorrow",
		"bucket/Stack/cfncompat/signals//until-20261205T103000Z"} {
		if _, _, _, err := parseSignalHandleID(bad); err == nil {
			t.Errorf("%q accepted", bad)
		}
	}
}

// A FAILURE stored before the SUCCESS that would complete the count fails
// the wait even when one poll sees both, as CloudFormation fails at once.
func TestSignalWaitEarlierFailureWinsWithinOnePoll(t *testing.T) {
	cases := []struct {
		name    string
		count   int64
		target  *signalTarget
		signals [][2]string // status, UniqueId, in arrival order
	}{
		{"count 1", 1, nil, [][2]string{{"FAILURE", "a"}, {"SUCCESS", "b"}}},
		{"count 2", 2, nil, [][2]string{{"FAILURE", "i-1"}, {"SUCCESS", "i-2"}, {"SUCCESS", "i-3"}}},
		{"group at 100%", 2, &signalTarget{Type: signalTargetASG, ID: "g", MinSuccessPercent: 100},
			[][2]string{{"SUCCESS", "i-1"}, {"FAILURE", "i-2"}, {"SUCCESS", "i-3"}}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			store := newFakeSignalStore()
			t0 := time.Now()
			for i, sg := range c.signals {
				store.signal(testKey, sg[0], sg[1], "", t0.Add(time.Duration(i)*time.Second))
			}
			var targets *fakeSignalTargets
			req := baseWait(c.count, time.Minute)
			if c.target != nil {
				targets = &fakeSignalTargets{created: map[string]time.Time{"g": t0.Add(-time.Hour)}}
				req.Target = c.target
			}
			res, err := testSignalEngine(store, targets).Wait(context.Background(), req)
			if err == nil || !strings.Contains(err.Error(), "FAILURE") {
				t.Fatalf("err = %v, res = %+v", err, res)
			}
			if store.listCalls != 1 {
				t.Errorf("listCalls = %d, want the one poll that saw every signal", store.listCalls)
			}
		})
	}
}

// The success that completes the count wins over a FAILURE stored after it.
func TestSignalWaitLaterFailureDoesNotUndoSuccess(t *testing.T) {
	store := newFakeSignalStore()
	t0 := time.Now()
	store.signal(testKey, "SUCCESS", "a", "", t0)
	store.signal(testKey, "FAILURE", "b", "", t0.Add(time.Second))
	res, err := testSignalEngine(store, nil).Wait(context.Background(), baseWait(1, time.Minute))
	if err != nil || len(res.Failures) != 0 || res.DataJSON() != `{"a":""}` {
		t.Fatalf("err = %v, res = %+v", err, res)
	}
}

func TestSignalWaitRejectsUniqueIDOutsideOneTo64(t *testing.T) {
	store := newFakeSignalStore()
	t0 := time.Now()
	store.put(testKey, []byte(`{"Status":"SUCCESS","Data":"x"}`), t0)
	store.signal(testKey, "SUCCESS", strings.Repeat("u", 65), "", t0.Add(time.Second))
	store.signal(testKey, "SUCCESS", strings.Repeat("é", 64), "ok", t0.Add(2*time.Second))
	res, err := testSignalEngine(store, nil).Wait(context.Background(), baseWait(1, time.Minute))
	if err != nil {
		t.Fatal(err)
	}
	if ids := res.UniqueIDs(); len(ids) != 1 || ids[0] != strings.Repeat("é", 64) {
		t.Errorf("ids = %q", ids)
	}
	if len(res.Warnings) != 2 || !strings.Contains(res.Warnings[0], "UniqueId") || !strings.Contains(res.Warnings[1], "UniqueId") {
		t.Errorf("warnings = %v", res.Warnings)
	}
}
