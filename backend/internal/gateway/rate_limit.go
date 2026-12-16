package gateway

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"strconv"
	"sync"
	"sync/atomic"
	"time"

	"github.com/redis/go-redis/v9"
	"go.uber.org/zap"
)

var (
	localRateMu      sync.Mutex
	localRateBuckets = map[string]*localRateBucket{}
	rateNonce        uint64
)

const localRateBucketLimit = 4_096

var errLocalRateBucketCapacity = errors.New("local LLM rate limiter capacity reached")

const sharedRateLimitScript = `
local key = KEYS[1]
local rpm = tonumber(ARGV[1]) or 0
local tpm = tonumber(ARGV[2]) or 0
local charge = tonumber(ARGV[3]) or 1
local nonce = ARGV[4]
local window = 60000
local now_parts = redis.call('TIME')
local now = tonumber(now_parts[1]) * 1000 + math.floor(tonumber(now_parts[2]) / 1000)
local cutoff = now - window
redis.call('ZREMRANGEBYSCORE', key, '-inf', cutoff)
local entries = redis.call('ZRANGE', key, 0, -1, 'WITHSCORES')
local count = #entries / 2
local used = 0
local charges = {}
local scores = {}
for i = 1, #entries, 2 do
  local token_charge = tonumber(string.match(entries[i], '|(%d+)$')) or 1
  table.insert(charges, token_charge)
  table.insert(scores, tonumber(entries[i + 1]))
  used = used + token_charge
end
if tpm > 0 and charge > tpm then charge = tpm end
if charge < 1 then charge = 1 end
local wait = 0
if rpm > 0 and count >= rpm then
  local remove_count = count - rpm + 1
  local rpm_wait = scores[remove_count] + window - now + 50
  if rpm_wait > wait then wait = rpm_wait end
end
if tpm > 0 and used + charge > tpm then
  local needed = used + charge - tpm
  local removed = 0
  for i = 1, #charges do
    removed = removed + charges[i]
    if removed >= needed then
      local tpm_wait = scores[i] + window - now + 50
      if tpm_wait > wait then wait = tpm_wait end
      break
    end
  end
end
if wait > 0 then return {0, wait} end
redis.call('ZADD', key, now, nonce .. '|' .. tostring(charge))
redis.call('PEXPIRE', key, 120000)
return {1, 0}
`

type localRateBucket struct {
	mu      sync.Mutex
	entries []localRateEntry
	// users and lastUsed are protected by localRateMu. A waiting request keeps
	// the bucket referenced so cleanup cannot split one credential across two
	// independent rate-limit windows.
	users    int
	lastUsed time.Time
}

type localRateEntry struct {
	at     time.Time
	tokens int
}

func pruneLocalRateBucketsLocked(now time.Time) {
	if len(localRateBuckets) < localRateBucketLimit {
		return
	}
	cutoff := now.Add(-60 * time.Second)
	for key, bucket := range localRateBuckets {
		if bucket == nil {
			delete(localRateBuckets, key)
			continue
		}
		if bucket.users > 0 {
			continue
		}
		bucket.mu.Lock()
		fresh := bucket.entries[:0]
		for _, entry := range bucket.entries {
			if entry.at.After(cutoff) {
				fresh = append(fresh, entry)
			}
		}
		bucket.entries = fresh
		empty := len(bucket.entries) == 0
		bucket.mu.Unlock()
		if empty {
			delete(localRateBuckets, key)
		}
	}
}

func acquireLocalRateBucket(key string, now time.Time) (*localRateBucket, error) {
	localRateMu.Lock()
	defer localRateMu.Unlock()
	if bucket := localRateBuckets[key]; bucket != nil {
		bucket.users++
		bucket.lastUsed = now
		return bucket, nil
	}
	pruneLocalRateBucketsLocked(now)
	if len(localRateBuckets) >= localRateBucketLimit {
		return nil, errLocalRateBucketCapacity
	}
	bucket := &localRateBucket{users: 1, lastUsed: now}
	localRateBuckets[key] = bucket
	return bucket, nil
}

func releaseLocalRateBucket(key string, bucket *localRateBucket) {
	localRateMu.Lock()
	if localRateBuckets[key] == bucket {
		if bucket.users > 0 {
			bucket.users--
		}
		bucket.lastUsed = time.Now()
	}
	localRateMu.Unlock()
}

// waitLocalRateLimits atomically reserves both request and token capacity. Keeping
// both limits in one bucket prevents an RPM slot from leaking while TPM waits.
func waitLocalRateLimits(ctx context.Context, key string, rpmLimit, tpmLimit, tokenCharge int, logger *zap.Logger) error {
	if rpmLimit <= 0 && tpmLimit <= 0 {
		return nil
	}
	if tokenCharge <= 0 {
		tokenCharge = 1
	}
	if tpmLimit > 0 && tokenCharge > tpmLimit {
		tokenCharge = tpmLimit
	}

	b, err := acquireLocalRateBucket(key, time.Now())
	if err != nil {
		return err
	}
	defer releaseLocalRateBucket(key, b)

	for {
		b.mu.Lock()
		now := time.Now()
		cutoff := now.Add(-60 * time.Second)
		fresh := b.entries[:0]
		usedTokens := 0
		for _, entry := range b.entries {
			if entry.at.After(cutoff) {
				fresh = append(fresh, entry)
				usedTokens += entry.tokens
			}
		}
		b.entries = fresh

		rpmBlocked := rpmLimit > 0 && len(b.entries) >= rpmLimit
		tpmBlocked := tpmLimit > 0 && usedTokens+tokenCharge > tpmLimit
		if !rpmBlocked && !tpmBlocked {
			b.entries = append(b.entries, localRateEntry{at: now, tokens: tokenCharge})
			b.mu.Unlock()
			return nil
		}

		waitDur := time.Duration(0)
		if rpmBlocked {
			removeCount := len(b.entries) - rpmLimit + 1
			waitDur = b.entries[removeCount-1].at.Add(60*time.Second).Sub(now) + 50*time.Millisecond
		}
		if tpmBlocked {
			needed := usedTokens + tokenCharge - tpmLimit
			removed := 0
			for _, entry := range b.entries {
				removed += entry.tokens
				if removed >= needed {
					tpmWait := entry.at.Add(60*time.Second).Sub(now) + 50*time.Millisecond
					if tpmWait > waitDur {
						waitDur = tpmWait
					}
					break
				}
			}
		}
		if waitDur < 50*time.Millisecond {
			waitDur = 50 * time.Millisecond
		}
		b.mu.Unlock()

		if logger != nil {
			logger.Debug("local LLM rate limit reached, waiting",
				zap.String("key", key),
				zap.Int("rpm_limit", rpmLimit),
				zap.Int("tpm_limit", tpmLimit),
				zap.Int("token_charge", tokenCharge),
				zap.Duration("wait", waitDur))
		}
		timer := time.NewTimer(waitDur)
		select {
		case <-ctx.Done():
			if !timer.Stop() {
				select {
				case <-timer.C:
				default:
				}
			}
			return ctx.Err()
		case <-timer.C:
		}
	}
}

func waitSharedRateLimits(
	ctx context.Context,
	client *redis.Client,
	key string,
	rpmLimit, tpmLimit, tokenCharge int,
	logger *zap.Logger,
) (bool, error) {
	if client == nil || (rpmLimit <= 0 && tpmLimit <= 0) {
		return false, nil
	}
	if tokenCharge <= 0 {
		tokenCharge = 1
	}
	digest := sha256.Sum256([]byte(key))
	redisKey := fmt.Sprintf("novelbuilder:llm_rate:%x", digest)
	for {
		nonce := strconv.FormatInt(time.Now().UnixNano(), 10) + "-" + strconv.FormatUint(atomic.AddUint64(&rateNonce, 1), 10)
		result, err := client.Eval(ctx, sharedRateLimitScript, []string{redisKey}, rpmLimit, tpmLimit, tokenCharge, nonce).Result()
		if err != nil {
			if logger != nil {
				logger.Warn("shared LLM rate limiter unavailable; using process-local fallback", zap.Error(err))
			}
			return false, nil
		}
		values, ok := result.([]interface{})
		if !ok || len(values) != 2 {
			return true, fmt.Errorf("invalid shared rate limiter response")
		}
		allowed, okAllowed := values[0].(int64)
		waitMillis, okWait := values[1].(int64)
		if !okAllowed || !okWait {
			return true, fmt.Errorf("invalid shared rate limiter values")
		}
		if allowed == 1 {
			return true, nil
		}
		if waitMillis < 50 {
			waitMillis = 50
		}
		if logger != nil {
			logger.Debug("shared LLM rate limit reached",
				zap.String("key", key), zap.Int64("wait_ms", waitMillis))
		}
		timer := time.NewTimer(time.Duration(waitMillis) * time.Millisecond)
		select {
		case <-ctx.Done():
			if !timer.Stop() {
				select {
				case <-timer.C:
				default:
				}
			}
			return true, ctx.Err()
		case <-timer.C:
		}
	}
}
