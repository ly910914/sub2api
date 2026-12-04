//go:build integration

package repository

import (
	"context"
	"sync"
	"testing"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/stretchr/testify/require"
)

func TestOpenAIQualityClaimAndPause(t *testing.T) {
	ctx := context.Background()
	db := integrationDB
	repo := newAccountRepositoryWithSQL(integrationEntClient, db, nil)
	var id int64
	require.NoError(t, db.QueryRow(`INSERT INTO accounts(name,platform,type,status,schedulable)
		VALUES('quality-test','openai','apikey','active',true) RETURNING id`).Scan(&id))
	t.Cleanup(func() { _, _ = db.Exec("DELETE FROM accounts WHERE id=$1", id) })
	claim := func(at time.Time) *service.OpenAIQualityLease {
		t.Helper()
		lease, err := repo.ClaimOpenAIQuality(ctx, id, at, false)
		require.NoError(t, err)
		return lease
	}
	finish := func(lease *service.OpenAIQualityLease, state, answer string, wantSaved bool) {
		t.Helper()
		result := &service.OpenAIQualityResult{State: state, Answer: answer, RawText: answer, Model: "gpt-6-astra", DurationMs: 123}
		saved, err := repo.FinishOpenAIQuality(ctx, lease, result)
		require.NoError(t, err)
		require.Equal(t, wantSaved, saved)
		if saved {
			require.False(t, result.CheckedAt.IsZero())
			if state == "passed" || state == "failed" {
				require.Equal(t, answer, result.LastValid.Answer)
			}
		}
	}
	check := func(active bool, state string) {
		t.Helper()
		var schedulable bool
		var result string
		require.NoError(t, db.QueryRow(`SELECT schedulable,COALESCE(extra->'openai_quality_result'->>'state','') FROM accounts WHERE id=$1`, id).Scan(&schedulable, &result))
		require.Equal(t, active, schedulable)
		require.Equal(t, state, result)
	}
	require.Nil(t, claim(time.Now()), "checks are off by default")
	_, err := db.Exec(`UPDATE accounts SET extra='{"openai_quality_enabled":true}' WHERE id=$1`, id)
	require.NoError(t, err)
	background := func(after time.Duration) *service.OpenAIQualityLease {
		t.Helper()
		lease, err := repo.ClaimOpenAIQuality(ctx, 0, time.Now().Add(after), false)
		require.NoError(t, err)
		return lease
	}
	require.Nil(t, background(time.Hour), "healthy accounts need traffic")
	var leases [4]*service.OpenAIQualityLease
	var errs [4]error
	var wg sync.WaitGroup
	for i := range leases {
		wg.Go(func() { leases[i], errs[i] = repo.ClaimOpenAIQuality(ctx, id, time.Now(), false) })
	}
	wg.Wait()
	var first *service.OpenAIQualityLease
	for i, lease := range leases {
		require.NoError(t, errs[i])
		if lease != nil {
			require.Nil(t, first, "only one worker may probe this account")
			first = lease
		}
	}
	require.NotNil(t, first)
	finish(first, "error", "", true)
	check(true, "error")
	require.Nil(t, claim(time.Now().Add(55*time.Second)))
	manual, err := repo.ClaimOpenAIQuality(ctx, id, time.Now(), true)
	require.NoError(t, err)
	require.NotNil(t, manual)
	finish(manual, "passed", "21", true)
	var raw, model string
	var duration int64
	require.NoError(t, db.QueryRow(`SELECT extra #>> '{openai_quality_result,raw_text}',
		extra #>> '{openai_quality_result,model}', (extra #>> '{openai_quality_result,duration_ms}')::bigint
		FROM accounts WHERE id=$1`, id).Scan(&raw, &model, &duration))
	require.Equal(t, "21", raw)
	require.Equal(t, "gpt-6-astra", model)
	require.EqualValues(t, 123, duration)
	manual, err = repo.ClaimOpenAIQuality(ctx, id, time.Now(), true)
	require.NoError(t, err)
	finish(manual, "unknown", "", true)
	var lastAnswer string
	require.NoError(t, db.QueryRow(`SELECT extra #>> '{openai_quality_result,last_valid,answer}' FROM accounts WHERE id=$1`, id).Scan(&lastAnswer))
	require.Equal(t, "21", lastAnswer)
	second := claim(time.Now().Add(61 * time.Second))
	require.NotNil(t, second)
	_, err = db.Exec(`UPDATE accounts SET extra='{"openai_quality_enabled":false}' WHERE id=$1`, id)
	require.NoError(t, err)
	finish(second, "failed", "22", false)
	check(true, "unknown")
	require.Nil(t, claim(time.Now().Add(time.Hour)))
	_, err = db.Exec(`UPDATE accounts SET extra='{"openai_quality_interval_minutes":5,"openai_quality_enabled":true}' WHERE id=$1`, id)
	require.NoError(t, err)
	third := claim(time.Now())
	require.NotNil(t, third)
	finish(third, "failed", "22", true)
	check(false, "failed")
	require.Nil(t, background(55*time.Second))
	retry := background(61 * time.Second)
	require.NotNil(t, retry)
	require.True(t, retry.Paused)
	finish(retry, "error", "", true)
	check(false, "error")
	retry = background(61 * time.Second)
	require.NotNil(t, retry)
	finish(retry, "passed", "21", true)
	check(true, "passed")
	require.Nil(t, background(time.Hour), "a recovered account waits for traffic")
	require.Nil(t, claim(time.Now().Add(2*time.Minute)), "back to the configured five-minute interval")
	finish(third, "failed", "22", false)
	check(true, "passed")

	lease := claim(time.Now().Add(6 * time.Minute))
	require.NotNil(t, lease)
	finish(lease, "failed", "22", true)
	retry = background(61 * time.Second)
	require.NotNil(t, retry)
	require.NoError(t, repo.SetSchedulable(ctx, id, false))
	finish(retry, "passed", "21", false)
	check(false, "failed")
	require.Nil(t, background(time.Hour), "explicit manual pause wins over recovery")
}
