package gateway

import (
	"bytes"
	"crypto/sha256"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestImageMCPStoreSweepsExpiredIdleJobsAndFiles(t *testing.T) {
	stopStore := func(t *testing.T, s *Server) {
		t.Helper()
		t.Cleanup(func() {
			s.imageStore.running.Wait()
			s.imageStore.mu.Lock()
			s.imageStore.sweep.stop()
			s.imageStore.mu.Unlock()
		})
	}

	t.Run("fastDrawDropsJobImmediately", func(t *testing.T) {
		fresh(t)
		s := New()
		s.imageStore.ttl = time.Hour
		stopStore(t, s)
		req := httptest.NewRequest(http.MethodPost, ImageMCPPath, nil)
		j := s.imageMCPStart("", nil, func() map[string]any {
			return toolResult("inline-image-result", false)
		})
		res := s.imageMCPAwait(req, j, true)
		if res["isError"] == true {
			t.Fatalf("unexpected error result: %v", res)
		}
		s.imageStore.running.Wait()
		s.imageStore.mu.Lock()
		jobs := len(s.imageStore.jobs)
		timer := s.imageStore.sweep.timer
		s.imageStore.mu.Unlock()
		if jobs != 0 || timer != nil {
			t.Fatalf("fast completed job retained: jobs=%d timer=%v", jobs, timer != nil)
		}
	})

	t.Run("slowJobExpiresWhileIdleAndStaysWhileRunning", func(t *testing.T) {
		fresh(t)
		s := New()
		s.imageStore.ttl = 60 * time.Millisecond
		stopStore(t, s)
		gate := make(chan struct{})
		closed := false
		closeGate := func() {
			if !closed {
				closed = true
				close(gate)
			}
		}
		t.Cleanup(closeGate)
		j := s.imageMCPStart("", nil, func() map[string]any {
			<-gate
			return toolResult("slow-inline-image", false)
		})
		time.Sleep(80 * time.Millisecond)
		s.imageStore.mu.Lock()
		runningJobs := len(s.imageStore.jobs)
		s.imageStore.mu.Unlock()
		if runningJobs != 1 {
			t.Fatalf("running job dropped before completion: jobs=%d", runningJobs)
		}
		closeGate()
		<-j.done
		s.imageStore.running.Wait()

		req := httptest.NewRequest(http.MethodPost, ImageMCPPath, nil)
		if res := s.imageMCPResult(req, j.id); res["isError"] == true {
			t.Fatalf("completed job missing before TTL: %v", res)
		}
		waitUntil(t, time.Second, func() bool {
			s.imageStore.mu.Lock()
			defer s.imageStore.mu.Unlock()
			return len(s.imageStore.jobs) == 0 && s.imageStore.sweep.timer == nil
		})
		if res := s.imageMCPResult(req, j.id); res["isError"] != true {
			t.Fatalf("expired job still returned result: %v", res)
		}
	})

	t.Run("expiredJobRejectedOnLookupBeforeSweep", func(t *testing.T) {
		fresh(t)
		s := New()
		var clkMu sync.Mutex
		cur := time.Now()
		s.imageStore.ttl = time.Hour
		s.imageStore.now = func() time.Time {
			clkMu.Lock()
			defer clkMu.Unlock()
			return cur
		}
		stopStore(t, s)
		j := s.imageMCPStart("", nil, func() map[string]any {
			return toolResult("stale-job", false)
		})
		<-j.done
		s.imageStore.running.Wait()

		clkMu.Lock()
		cur = cur.Add(time.Hour + time.Second)
		clkMu.Unlock()
		req := httptest.NewRequest(http.MethodPost, ImageMCPPath, nil)
		if res := s.imageMCPResult(req, j.id); res["isError"] != true {
			t.Fatalf("expired job returned result before sweep: %v", res)
		}
		s.imageStore.mu.Lock()
		jobs := len(s.imageStore.jobs)
		timer := s.imageStore.sweep.timer
		s.imageStore.mu.Unlock()
		if jobs != 0 || timer != nil {
			t.Fatalf("expired job not dropped on lookup: jobs=%d timer=%v", jobs, timer != nil)
		}
	})

	t.Run("keptFileSweepsIdle", func(t *testing.T) {
		fresh(t)
		s := New()
		s.imageStore.ttl = 30 * time.Millisecond
		stopStore(t, s)
		at := s.imageMCPKeepFile(bytes.Repeat([]byte("p"), 2048), "image/png", "")
		name, _, _ := strings.Cut(at, "?")
		s.imageStore.mu.Lock()
		f := s.imageStore.files[name]
		diskPath := ""
		if f != nil {
			diskPath = f.path
		}
		files, held := len(s.imageStore.files), s.imageStore.bytes
		s.imageStore.mu.Unlock()
		if files != 1 || held != 2048 {
			t.Fatalf("kept file state: files=%d bytes=%d", files, held)
		}
		waitUntil(t, time.Second, func() bool {
			s.imageStore.mu.Lock()
			defer s.imageStore.mu.Unlock()
			return len(s.imageStore.files) == 0 && len(s.imageStore.order) == 0 && s.imageStore.bytes == 0 && s.imageStore.sweep.timer == nil
		})
		if diskPath != "" {
			if _, err := os.Stat(diskPath); !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("expired file still on disk (%s): %v", diskPath, err)
			}
		}
	})

	t.Run("fileAndJobShareSingleSweep", func(t *testing.T) {
		fresh(t)
		s := New()
		s.imageStore.ttl = 40 * time.Millisecond
		stopStore(t, s)
		s.imageMCPKeepFile(bytes.Repeat([]byte("f"), 1024), "image/png", "")
		time.Sleep(20 * time.Millisecond)
		j := s.imageMCPStart("", nil, func() map[string]any {
			return toolResult("later-job", false)
		})
		<-j.done
		s.imageStore.running.Wait()
		waitUntil(t, time.Second, func() bool {
			s.imageStore.mu.Lock()
			defer s.imageStore.mu.Unlock()
			return len(s.imageStore.files) == 0 && len(s.imageStore.jobs) == 0 && len(s.imageStore.order) == 0 && s.imageStore.bytes == 0 && s.imageStore.sweep.timer == nil
		})
	})
}

func TestHEICCacheSweepsExpiredIdleEntries(t *testing.T) {
	stopCache := func(t *testing.T, c *heicCacheStore) {
		t.Helper()
		t.Cleanup(func() {
			c.Lock()
			c.sweep.stop()
			c.Unlock()
		})
	}

	t.Run("expiresWhileIdle", func(t *testing.T) {
		c := &heicCacheStore{ttl: 30 * time.Millisecond}
		stopCache(t, c)
		kPos := sha256.Sum256([]byte("heic-positive"))
		kNeg := sha256.Sum256([]byte("heic-negative"))
		c.put(kPos, heicResult{mime: "image/jpeg", data: bytes.Repeat([]byte("j"), 2048)})
		c.put(kNeg, heicResult{})
		if got, ok := c.get(kPos); !ok || got.mime != "image/jpeg" || len(got.data) != 2048 {
			t.Fatalf("positive entry missing before TTL: ok=%v mime=%q len=%d", ok, got.mime, len(got.data))
		}
		if got, ok := c.get(kNeg); !ok || got.data != nil {
			t.Fatalf("negative entry missing before TTL: ok=%v len=%d", ok, len(got.data))
		}
		waitUntil(t, time.Second, func() bool {
			c.Lock()
			defer c.Unlock()
			return len(c.m) == 0 && len(c.order) == 0 && c.size == 0 && c.sweep.timer == nil
		})
	})

	t.Run("hitRefreshesTTLAndReschedulesSweep", func(t *testing.T) {
		c := &heicCacheStore{ttl: 80 * time.Millisecond}
		stopCache(t, c)
		k := sha256.Sum256([]byte("heic-refresh"))
		c.put(k, heicResult{mime: "image/jpeg", data: bytes.Repeat([]byte("r"), 1024)})
		time.Sleep(45 * time.Millisecond)
		if _, ok := c.get(k); !ok {
			t.Fatal("entry expired before refreshed TTL")
		}
		time.Sleep(45 * time.Millisecond)
		if _, ok := c.get(k); !ok {
			t.Fatal("refreshed entry expired at initial TTL")
		}
		waitUntil(t, time.Second, func() bool {
			c.Lock()
			defer c.Unlock()
			return len(c.m) == 0 && len(c.order) == 0 && c.size == 0 && c.sweep.timer == nil
		})
	})

	t.Run("expiredEntryDroppedOnLookupBeforeSweep", func(t *testing.T) {
		var clkMu sync.Mutex
		cur := time.Now()
		c := &heicCacheStore{
			ttl: time.Hour,
			now: func() time.Time {
				clkMu.Lock()
				defer clkMu.Unlock()
				return cur
			},
		}
		stopCache(t, c)
		k := sha256.Sum256([]byte("heic-stale"))
		c.put(k, heicResult{mime: "image/png", data: bytes.Repeat([]byte("s"), 1024)})
		clkMu.Lock()
		cur = cur.Add(time.Hour + time.Second)
		clkMu.Unlock()
		if _, ok := c.get(k); ok {
			t.Fatal("expired entry returned hit before sweep")
		}
		c.Lock()
		mLen, oLen, sz, timer := len(c.m), len(c.order), c.size, c.sweep.timer
		c.Unlock()
		if mLen != 0 || oLen != 0 || sz != 0 || timer != nil {
			t.Fatalf("expired entry left state: m=%d order=%d size=%d timer=%v", mLen, oLen, sz, timer != nil)
		}
	})

	t.Run("trimsSpareCapacityOnPut", func(t *testing.T) {
		c := &heicCacheStore{ttl: time.Hour}
		stopCache(t, c)
		k := sha256.Sum256([]byte("heic-oversized-cap"))
		buf := make([]byte, 4096, 65536)
		buf[0] = 0xff
		c.put(k, heicResult{mime: "image/jpeg", data: buf})
		got, ok := c.get(k)
		if !ok {
			t.Fatal("cached entry missing")
		}
		if len(got.data) != 4096 || cap(got.data) >= 65536 || got.data[0] != 0xff {
			t.Fatalf("unexpected cached slice: len=%d cap=%d first=%x", len(got.data), cap(got.data), got.data[0])
		}
	})

	t.Run("evictionRespectsEntryBound", func(t *testing.T) {
		c := &heicCacheStore{ttl: time.Hour}
		stopCache(t, c)
		var keys [][32]byte
		for i := range heicCacheEntries + 5 {
			k := sha256.Sum256([]byte{byte(i), byte(i >> 8)})
			keys = append(keys, k)
			c.put(k, heicResult{mime: "image/jpeg", data: []byte{byte(i)}})
		}
		c.Lock()
		mLen, oLen, sz := len(c.m), len(c.order), c.size
		c.Unlock()
		if mLen != heicCacheEntries || oLen != heicCacheEntries || sz != heicCacheEntries {
			t.Fatalf("bounded cache state: m=%d order=%d size=%d", mLen, oLen, sz)
		}
		for i := range 5 {
			if _, ok := c.get(keys[i]); ok {
				t.Fatalf("oldest entry %d still present after eviction", i)
			}
		}
		for i := 5; i < len(keys); i++ {
			if _, ok := c.get(keys[i]); !ok {
				t.Fatalf("retained entry %d missing", i)
			}
		}
	})
}
