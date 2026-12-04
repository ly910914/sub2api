package service

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	infraerrors "github.com/Wei-Shaw/sub2api/internal/pkg/errors"
	"github.com/Wei-Shaw/sub2api/internal/pkg/openai_compat"
	"github.com/google/uuid"
	cache "github.com/patrickmn/go-cache"
)

const OpenAIQualityEnabledKey = "openai_quality_enabled"
const openAIQualityModel = "gpt-6-astra"
const openAIQualityPrompt = `在一个黑色的袋子里放有三种口味的糖果，每种糖果有两种不同的形状（圆形和五角星形，不同的形状靠手感可以分辨）。现已知不同口味的糖和不同形状的数量统计如下表。参赛者需要在活动前决定摸出的糖果数目，那么，最少取出多少个糖果才能保证手中同时拥有不同形状的苹果味和桃子味的糖？（同时手中有圆形苹果味匹配五角星桃子味糖果，或者有圆形桃子味匹配五角星苹果味糖果都满足要求）
苹果味 桃子味 西瓜味
圆形 7 9 8
五角星形 7 6 4
最终结果只输出整数`

var openAIQualityAnswer = regexp.MustCompile(`^(?:(?:最终答案|最终结论|答案)\s*[:：是为]?\s*|(?:最少|至少)(?:需要|取出|摸出)?\s*)?([0-9]+)\s*(?:个(?:糖果)?)?[。.!！]?$`)

func openAIQualityOutputText(output []json.RawMessage) string {
	var text strings.Builder
	for _, item := range output {
		var msg struct {
			Type    string
			Role    string
			Content []struct{ Type, Text string }
		}
		if json.Unmarshal(item, &msg) != nil || msg.Type != "message" || msg.Role != "assistant" {
			continue
		}
		for _, part := range msg.Content {
			if part.Type == "output_text" {
				text.WriteString(part.Text)
			}
		}
	}
	return text.String()
}

func judgeOpenAIQualityText(text string) (string, string) {
	answer := strings.TrimSpace(strings.NewReplacer("**", "", "__", "").Replace(text))
	lastLine := strings.TrimSpace(answer[strings.LastIndexByte(answer, '\n')+1:])
	match := openAIQualityAnswer.FindStringSubmatch(lastLine)
	if match == nil {
		return "unknown", ""
	}
	if strings.TrimLeft(match[1], "0") == "21" {
		return "passed", "21"
	}
	return "failed", match[1][:min(len(match[1]), 64)]
}

type openAIQualityRepository interface {
	ClaimOpenAIQuality(ctx context.Context, id int64, requestedAt time.Time, manual bool) (*OpenAIQualityLease, error)
	ReleaseOpenAIQuality(ctx context.Context, id int64, lease time.Time) error
	FinishOpenAIQuality(ctx context.Context, lease *OpenAIQualityLease, result *OpenAIQualityResult) (bool, error)
}

type OpenAIQualityLease struct {
	ID        int64
	Until     time.Time
	StartedAt time.Time
	Paused    bool
}

type OpenAIQualityResult struct {
	StartedAt    time.Time             `json:"started_at"`
	State        string                `json:"state"`
	Answer       string                `json:"answer"`
	Model        string                `json:"model"`
	CheckedAt    time.Time             `json:"checked_at"`
	DurationMs   int64                 `json:"duration_ms"`
	RawText      string                `json:"raw_text"`
	RawTruncated bool                  `json:"raw_truncated,omitempty"`
	LastValid    *OpenAIQualityVerdict `json:"last_valid,omitempty"`
}

type OpenAIQualityVerdict struct {
	State     string    `json:"state"`
	Answer    string    `json:"answer"`
	CheckedAt time.Time `json:"checked_at"`
}

type openAIQualityRequest struct {
	id     int64
	at     time.Time
	manual bool
}

type openAIQualityMonitor struct {
	queue   chan openAIQualityRequest
	recent  *cache.Cache
	repo    openAIQualityRepository
	tests   *AccountTestService
	cancel  context.CancelFunc
	workers sync.WaitGroup
}

func newOpenAIQualityMonitor(repo openAIQualityRepository, tests *AccountTestService) *openAIQualityMonitor {
	ctx, cancel := context.WithCancel(context.Background())
	m := &openAIQualityMonitor{repo: repo, tests: tests, cancel: cancel,
		queue: make(chan openAIQualityRequest, 256), recent: cache.New(time.Minute, time.Minute)}
	for range 2 {
		m.workers.Go(func() {
			for ctx.Err() == nil {
				select {
				case <-ctx.Done():
					return
				case req := <-m.queue:
					_, err := m.check(ctx, req)
					m.recent.Set(strconv.FormatInt(req.id, 10), true, time.Second)
					if err != nil && ctx.Err() == nil {
						slog.Warn("Request-triggered OpenAI quality check failed", "account_id", req.id, "error", err)
					}
				}
			}
		})
	}
	for range 2 {
		m.workers.Go(func() {
			for ctx.Err() == nil {
				result, err := m.check(ctx, openAIQualityRequest{at: time.Now()})
				if err != nil && ctx.Err() == nil {
					slog.Warn("Scheduled OpenAI quality check failed", "error", err)
				}
				if result != nil {
					continue // Drain other due accounts before sleeping.
				}
				select {
				case <-ctx.Done():
					return
				case <-time.After(3 * time.Second):
				}
			}
		})
	}
	return m
}

// Only an opted-in account selected by a business request enters this queue.
func (s *OpenAIGatewayService) NotifyOpenAIQuality(account *Account) {
	if s == nil || s.qualityMonitor == nil || !account.SupportsOpenAIQuality() || !account.Schedulable || account.Extra[OpenAIQualityEnabledKey] != true {
		return
	}
	m := s.qualityMonitor
	key := strconv.FormatInt(account.ID, 10)
	if m.recent.Add(key, true, cache.NoExpiration) != nil {
		return
	}
	select {
	case m.queue <- openAIQualityRequest{id: account.ID, at: time.Now()}:
	default:
		m.recent.Delete(key)
	}
}

// A WebSocket retains the account selected at handshake. Later turns must
// observe a pause (or a switch edit) applied while the connection was idle.
func (s *OpenAIGatewayService) OpenAIQualityAllowsNextTurn(ctx context.Context, account *Account) bool {
	if s.qualityMonitor == nil || !account.SupportsOpenAIQuality() {
		return true
	}
	latest, err := s.getSchedulableAccount(ctx, account.ID)
	if err != nil || latest == nil || !latest.IsSchedulable() {
		return false
	}
	s.NotifyOpenAIQuality(latest)
	return true
}

func (a *Account) SupportsOpenAIQuality() bool {
	return a != nil && !a.IsShadow() && !a.IsPrismEnabled() && (a.IsOpenAIOAuthLike() || a.IsOpenAIApiKey())
}

// RunOpenAIQualityCheck runs the saved account immediately using the same
// database lease, upstream transport and pause decision as scheduled checks.
func (s *AccountTestService) RunOpenAIQualityCheck(ctx context.Context, id int64) (*OpenAIQualityResult, error) {
	if s == nil || s.openaiGatewayService == nil || s.openaiGatewayService.qualityMonitor == nil {
		return nil, infraerrors.ServiceUnavailable("QUALITY_UNAVAILABLE", "Quality checks are unavailable")
	}
	result, err := s.openaiGatewayService.qualityMonitor.check(ctx, openAIQualityRequest{id: id, at: time.Now(), manual: true})
	if err == nil && result == nil {
		return nil, infraerrors.Conflict("QUALITY_NOT_READY", "Account is unavailable, quality checks are disabled, or another check is in progress")
	}
	return result, err
}

func (m *openAIQualityMonitor) check(parent context.Context, req openAIQualityRequest) (*OpenAIQualityResult, error) {
	ctx, cancel := context.WithTimeout(parent, 2*time.Minute)
	defer cancel()
	lease, err := m.repo.ClaimOpenAIQuality(ctx, req.id, req.at, req.manual)
	if err != nil || lease == nil {
		return nil, err
	}
	account, err := m.tests.accountRepo.GetByID(ctx, lease.ID)
	if err != nil {
		if releaseErr := m.repo.ReleaseOpenAIQuality(ctx, lease.ID, lease.Until); releaseErr != nil {
			return nil, releaseErr
		}
		return nil, err
	}
	gateway := m.tests.openaiGatewayService
	if !account.SupportsOpenAIQuality() || (!account.Schedulable && !lease.Paused) || !account.isAvailableForScheduling() ||
		account.Extra[OpenAIQualityEnabledKey] != true || gateway.isOpenAIAccountBlockedBySchedulingThreshold(ctx, account) ||
		gateway.isOpenAIAccountRequestRuntimeBlocked(account, openAIQualityModel, false) || gateway.isOpenAIProxyStreamQuarantined(ctx, account) {
		return nil, m.repo.ReleaseOpenAIQuality(ctx, lease.ID, lease.Until)
	}
	started := time.Now()
	result := &OpenAIQualityResult{State: "error", Model: openAIQualityModel, StartedAt: lease.StartedAt}
	// A quality verdict applies only to the fixed model. Respect the account's
	// allowlist and reject any mapping that would silently test another model.
	mapped := account.GetMappedModel(openAIQualityModel)
	if account.IsOpenAIOAuthLike() {
		mapped = normalizeOpenAIModelForUpstream(account, mapped)
	}
	if account.IsModelSupported(openAIQualityModel) && mapped == openAIQualityModel {
		var text string
		var probeErr error
		if account.IsOpenAIApiKey() {
			text, probeErr = m.tests.openAIAPIKeyQualityText(ctx, account)
		} else {
			job := &OpenAIWarmupJob{Model: openAIQualityModel, Config: OpenAIWarmupConfig{Prompt: openAIQualityPrompt}, SessionID: uuid.NewString()}
			var turn OpenAIWarmupResult
			turn, probeErr = m.tests.ExecuteOpenAIWarmupTurn(ctx, account, job)
			if probeErr == nil && len(turn.History) > 0 {
				text = openAIQualityOutputText(turn.History[len(turn.History)-1].Output)
			}
		}
		if probeErr == nil {
			result.State, result.Answer = judgeOpenAIQualityText(text)
			// Judge the complete reply before retaining a bounded display copy.
			result.RawText = strings.ReplaceAll(text, "\x00", "�")
			const maxRawBytes = 12000
			if len(result.RawText) > maxRawBytes {
				end := maxRawBytes
				for !utf8.RuneStart(result.RawText[end]) {
					end--
				}
				result.RawText = result.RawText[:end]
				result.RawTruncated = true
			}
		}
	}
	result.DurationMs = time.Since(started).Milliseconds()
	// A probe timeout is a recorded error. Use a separate deadline for the
	// write, still observing service shutdown.
	saveCtx, stop := context.WithTimeout(parent, 5*time.Second)
	defer stop()
	saved, err := m.repo.FinishOpenAIQuality(saveCtx, lease, result)
	if !saved || err != nil {
		return nil, err
	}
	return result, nil
}

// API key accounts use the account's relay URL and selected wire protocol.
// Require a completed answer before a wrong integer can change scheduling.
func (s *AccountTestService) openAIAPIKeyQualityText(ctx context.Context, account *Account) (string, error) {
	base, err := s.validateUpstreamBaseURL(account.GetOpenAIBaseURL())
	if err != nil {
		return "", err
	}
	key := account.GetOpenAIProtocolAPIKey()
	if key == "" {
		return "", errors.New("missing OpenAI API key")
	}
	responses := openai_compat.ShouldUseResponsesAPI(account.Extra)
	endpoint := buildOpenAIResponsesURLForPlatform(account.Platform, base)
	payload := map[string]any{"model": openAIQualityModel, "input": openAIQualityPrompt, "store": false}
	if !responses {
		endpoint = buildOpenAIChatCompletionsURL(base)
		payload = createOpenAIChatCompletionsTestPayload(openAIQualityModel, openAIQualityPrompt)
	}
	payload["stream"] = false
	body, err := json.Marshal(payload)
	if err != nil {
		return "", err
	}
	req, err := http.NewRequestWithContext(WithHTTPUpstreamProfile(ctx, HTTPUpstreamProfileOpenAI), http.MethodPost, endpoint, bytes.NewReader(body))
	if err != nil {
		return "", err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json")
	req.Header.Set("Authorization", "Bearer "+key)
	account.ApplyHeaderOverrides(ctx, req.Header)
	proxyURL := ""
	if account.ProxyID != nil {
		if account.Proxy == nil {
			return "", errors.New("account proxy is unavailable")
		}
		proxyURL = account.Proxy.URL()
	}
	resp, err := s.doOpenAIAccountTestUpstream(req, proxyURL, account, true)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("quality check returned HTTP %d", resp.StatusCode)
	}
	var reply struct {
		Status  string            `json:"status"`
		Output  []json.RawMessage `json:"output"`
		Choices []struct {
			Finish  string `json:"finish_reason"`
			Message struct {
				Content string `json:"content"`
			} `json:"message"`
		} `json:"choices"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 2<<20)).Decode(&reply); err != nil {
		return "", err
	}
	if responses && reply.Status == "completed" {
		return openAIQualityOutputText(reply.Output), nil
	}
	if !responses && len(reply.Choices) > 0 && reply.Choices[0].Finish == "stop" {
		return reply.Choices[0].Message.Content, nil
	}
	return "", errors.New("incomplete OpenAI quality response")
}
