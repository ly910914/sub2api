package service

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"
	"unicode/utf8"

	cache "github.com/patrickmn/go-cache"
	"github.com/stretchr/testify/require"
)

type qualityTestRepo struct {
	warmupTestAccounts
	account       *Account
	state, answer string
}

func TestOpenAIQualityBusinessNotifications(t *testing.T) {
	m := &openAIQualityMonitor{queue: make(chan openAIQualityRequest, 8), recent: cache.New(time.Minute, 0)}
	account := warmupTestAccount()
	account.Extra = nil
	repo := &qualityTestRepo{account: account}
	gateway := &OpenAIGatewayService{accountRepo: repo, qualityMonitor: m}
	gateway.NotifyOpenAIQuality(account)
	require.Empty(t, m.queue)
	account.Extra = map[string]any{OpenAIQualityEnabledKey: true}
	gateway.NotifyOpenAIQuality(account)
	gateway.NotifyOpenAIQuality(account)
	require.Len(t, m.queue, 1)
	require.Equal(t, account.ID, (<-m.queue).id)

	disabled := *account
	disabled.ID++
	disabled.Extra = map[string]any{OpenAIQualityEnabledKey: false}
	gateway.NotifyOpenAIQuality(&disabled)
	disabled.Extra = map[string]any{OpenAIQualityEnabledKey: true}
	disabled.Type = AccountTypeAPIKey
	gateway.NotifyOpenAIQuality(&disabled)
	require.Len(t, m.queue, 1)
	require.Equal(t, disabled.ID, (<-m.queue).id)
	disabled.ID++
	disabled.Extra = map[string]any{"prism_enabled": true, OpenAIQualityEnabledKey: true}
	gateway.NotifyOpenAIQuality(&disabled)
	require.Empty(t, m.queue)

	// The live WebSocket still holds the previous, schedulable snapshot.
	live := *account
	live.Schedulable = false
	repo.account = &live
	require.False(t, gateway.OpenAIQualityAllowsNextTurn(context.Background(), account))
	require.Empty(t, m.queue)
}

func (r *qualityTestRepo) GetByID(context.Context, int64) (*Account, error) { return r.account, nil }
func (r *qualityTestRepo) ClaimOpenAIQuality(context.Context, int64, time.Time, bool) (*OpenAIQualityLease, error) {
	return &OpenAIQualityLease{ID: r.account.ID, Until: time.Now().Add(3 * time.Minute), StartedAt: time.Now(), Paused: !r.account.Schedulable}, nil
}
func (r *qualityTestRepo) ReleaseOpenAIQuality(context.Context, int64, time.Time) error { return nil }
func (r *qualityTestRepo) FinishOpenAIQuality(_ context.Context, _ *OpenAIQualityLease, result *OpenAIQualityResult) (bool, error) {
	r.state, r.answer = result.State, result.Answer
	return true, nil
}

type recoveryQualityTestRepo struct {
	qualityTestRepo
	once     sync.Once
	finished chan *OpenAIQualityResult
}

func (r *recoveryQualityTestRepo) ClaimOpenAIQuality(_ context.Context, id int64, at time.Time, _ bool) (*OpenAIQualityLease, error) {
	var lease *OpenAIQualityLease
	if id == 0 {
		r.once.Do(func() {
			lease = &OpenAIQualityLease{ID: r.account.ID, StartedAt: at, Until: at.Add(3 * time.Minute), Paused: true}
		})
	}
	return lease, nil
}

func (r *recoveryQualityTestRepo) FinishOpenAIQuality(_ context.Context, _ *OpenAIQualityLease, result *OpenAIQualityResult) (bool, error) {
	r.finished <- result
	return true, nil
}

func TestOpenAIQualityRecoveryWithoutBusinessTraffic(t *testing.T) {
	account := warmupTestAccount()
	account.Extra = map[string]any{OpenAIQualityEnabledKey: true}
	account.Schedulable = false
	repo := &recoveryQualityTestRepo{qualityTestRepo: qualityTestRepo{account: account}, finished: make(chan *OpenAIQualityResult, 1)}
	upstream := warmupTestUpstream{call: func(_ *http.Request) (*http.Response, error) {
		sse := strings.Replace(warmupCompletedSSE, "OK", "21", 1)
		return &http.Response{StatusCode: 200, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(sse))}, nil
	}}
	gateway := &OpenAIGatewayService{accountRepo: repo, httpUpstream: upstream}
	monitor := newOpenAIQualityMonitor(repo, &AccountTestService{accountRepo: repo, openaiGatewayService: gateway})
	defer func() { monitor.cancel(); monitor.workers.Wait() }()
	select {
	case result := <-repo.finished:
		require.Equal(t, "passed", result.State)
	case <-time.After(5 * time.Second):
		t.Fatal("background worker did not retry the paused account")
	}
}

func TestOpenAIQualityProbe(t *testing.T) {
	for _, tc := range []struct{ reply, state, answer string }{
		{"21", "passed", "21"},
		{"最少取出 021 个糖果。", "passed", "21"},
		{"曾经考虑 21\\n**最终答案：22**", "failed", "22"},
		{"a" + strings.Repeat("糖", 4001) + "\\n21", "passed", "21"},
		{"大约 21 或 22 个", "unknown", ""},
		{"", "unknown", ""},
		{"[incomplete]", "error", ""},
	} {
		t.Run(tc.state, func(t *testing.T) {
			account := warmupTestAccount()
			account.Extra = map[string]any{OpenAIQualityEnabledKey: true}
			repo := &qualityTestRepo{account: account}
			upstream := warmupTestUpstream{call: func(req *http.Request) (*http.Response, error) {
				var payload struct {
					Model string
					Input []struct{ Content []struct{ Text string } }
				}
				require.NoError(t, json.NewDecoder(req.Body).Decode(&payload))
				require.Equal(t, "gpt-6-astra", payload.Model)
				require.Equal(t, openAIQualityPrompt, payload.Input[0].Content[0].Text)
				sse := strings.Replace(warmupCompletedSSE, "OK", tc.reply, 1)
				if tc.reply == "[incomplete]" {
					sse = "data: [DONE]\n"
				}
				return &http.Response{StatusCode: 200, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(sse))}, nil
			}}
			gateway := &OpenAIGatewayService{accountRepo: repo, httpUpstream: upstream}
			m := &openAIQualityMonitor{repo: repo, tests: &AccountTestService{accountRepo: repo, openaiGatewayService: gateway}}
			result, err := m.check(context.Background(), openAIQualityRequest{id: account.ID, at: time.Now()})
			require.NoError(t, err)
			require.Equal(t, tc.state, repo.state)
			require.Equal(t, tc.answer, repo.answer)
			require.Equal(t, openAIQualityModel, result.Model)
			if len(tc.reply) > 12000 {
				require.True(t, result.RawTruncated)
				require.True(t, utf8.ValidString(result.RawText))
				require.LessOrEqual(t, len(result.RawText), 12000)
				require.True(t, strings.HasPrefix(tc.reply, result.RawText))
			} else if tc.state != "error" {
				require.Equal(t, strings.ReplaceAll(tc.reply, "\\n", "\n"), result.RawText)
			}
		})
	}
}
