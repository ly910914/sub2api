package service

import (
	"context"
	"math"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/domain"
)

// KeyModelPrice is a base-context quote in USD per token at the observation time.
// Nil means the price cannot be quoted. An explicit zero is free.
type KeyModelPrice struct {
	Model           string   `json:"model"`
	InputPrice      *float64 `json:"input_price"`
	OutputPrice     *float64 `json:"output_price"`
	CacheWritePrice *float64 `json:"cache_write_price"`
	CacheReadPrice  *float64 `json:"cache_read_price"`
}

type keyPriceTarget struct {
	platform string
	model    string
}

type keyPriceVariant struct {
	billingModel string
	upstream     string
	tier         string
}

type keyPriceQuery struct {
	gateway    *GatewayService
	key        *APIKey
	accounts   []Account
	fastPolicy *OpenAIFastPolicySettings
	rate       float64
	at         time.Time
}

// KeyModelPricing uses only the authenticated group's local catalog. It never
// contacts a provider or exposes the billing model behind a public alias.
func (s *GatewayService) KeyModelPricing(ctx context.Context, key *APIKey, rate float64, at time.Time) ([]KeyModelPrice, error) {
	if s == nil || s.billingService == nil || s.resolver == nil || key == nil || key.Group == nil || key.Group.ID <= 0 {
		return nil, errContextPricingResolverRequired
	}
	group := key.Group
	query := keyPriceQuery{gateway: s, key: key, rate: math.Max(0, rate), at: at}
	if s.accountRepo != nil {
		accounts, err := s.listModelCatalogAccounts(ctx, &group.ID)
		if err != nil {
			return nil, err
		}
		// Freeze account mappings once for the whole catalog, on local copies.
		query.accounts = slices.Clone(accounts)
		for i := range query.accounts {
			query.accounts[i].PrepareSharedSnapshot()
		}
	}
	catalog, err := s.keyPriceCatalog(ctx, group, query.accounts)
	if err != nil {
		return nil, err
	}
	if s.settingService != nil && groupSupportsOpenAIFast(group.Platform) && len(catalog) > 0 {
		query.fastPolicy, err = s.settingService.GetOpenAIFastPolicySettings(ctx)
		if err != nil {
			return nil, err
		}
	}
	ctx = s.withGroupContext(ctx, group)
	prices := make([]KeyModelPrice, 0, len(catalog))
	for name, targets := range catalog {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		var quote *KeyModelPrice
		for _, target := range targets {
			next, err := query.priceForTarget(ctx, name, target)
			if err != nil {
				return nil, err
			}
			quote = quote.commonWith(next)
		}
		if quote != nil {
			prices = append(prices, *quote)
		}
	}
	sort.Slice(prices, func(i, j int) bool { return prices[i].Model < prices[j].Model })
	return prices, nil
}

// With multiple eligible routes or accounts, publish each price on which all
// token quotes agree. A nil quote represents a restricted or non-token target.
func (p *KeyModelPrice) commonWith(other *KeyModelPrice) *KeyModelPrice {
	if p == nil {
		return other
	}
	if other != nil {
		common := func(a, b *float64) *float64 {
			if a != nil && b != nil && *a == *b {
				return a
			}
			return nil
		}
		p.InputPrice = common(p.InputPrice, other.InputPrice)
		p.OutputPrice = common(p.OutputPrice, other.OutputPrice)
		p.CacheWritePrice = common(p.CacheWritePrice, other.CacheWritePrice)
		p.CacheReadPrice = common(p.CacheReadPrice, other.CacheReadPrice)
	}
	return p
}

func (s *GatewayService) keyPriceCatalog(ctx context.Context, group *Group, accounts []Account) (map[string][]keyPriceTarget, error) {
	byPlatform := make(map[string][]string)
	if s.channelService != nil {
		channel, err := s.channelService.GetChannelForGroup(ctx, group.ID)
		if err != nil {
			return nil, err
		}
		for _, m := range channel.SupportedModels() {
			byPlatform[m.Platform] = append(byPlatform[m.Platform], m.Name)
		}
	}
	for _, card := range group.ModelPricing {
		platform := card.Platform
		if platform == "" {
			platform = group.Platform
		}
		byPlatform[platform] = append(byPlatform[platform], card.Models...)
	}
	platforms := make(map[string]struct{})
	for i := range accounts {
		platform := accounts[i].Platform
		if mixedListingAccountAllowed(group.Platform, &accounts[i]) {
			platform = group.Platform
		}
		platforms[platform] = struct{}{}
	}
	for platform := range platforms {
		if group.Platform != PlatformComposite && platform != group.Platform {
			continue
		}
		ids, _ := accountCatalogModelIDs(accounts, platform)
		if ids == nil && !IsMultiProtocolAPIKeyProvider(platform) {
			ids = defaultModelsListCandidateIDs(platform)
		} else if group.Platform == PlatformAnthropic && group.ModelAllowlist.Enabled {
			ids = append(ids, defaultModelsListCandidateIDs(platform)...)
		}
		if group.Platform == PlatformAnthropic {
			ids = expandAnthropicLongContextModels(group, ids, accounts)
		}
		byPlatform[platform] = append(byPlatform[platform], ids...)
	}

	catalog := make(map[string][]keyPriceTarget)
	for platform, ids := range byPlatform {
		if !isConcreteRequestPlatform(platform) || (platform != group.Platform && group.Platform != PlatformComposite) {
			continue
		}
		for _, id := range group.ModelAllowlist.FilterForListing(ids) {
			name := strings.TrimSpace(id)
			target := keyPriceTarget{platform: platform, model: name}
			if group.Platform == PlatformAnthropic {
				target.model = normalizeClaudeCodeLongContextModel(name)
			}
			if name != "" && !strings.Contains(name, "*") && !slices.Contains(catalog[name], target) {
				catalog[name] = append(catalog[name], target)
			}
		}
	}
	// A composite-wide group card does not introduce a second provider for
	// a model already discovered from a concrete platform.
	if group.Platform == PlatformComposite {
		for _, id := range group.ModelAllowlist.FilterForListing(byPlatform[PlatformComposite]) {
			name := strings.TrimSpace(id)
			if name == "" || strings.Contains(name, "*") || len(catalog[name]) != 0 {
				continue
			}
			platform, _ := DetectModelPlatform(name)
			catalog[name] = []keyPriceTarget{{platform: platform, model: name}}
		}
		if s.compositeResolver != nil && s.compositeResolver.repo != nil {
			routes, err := s.compositeResolver.repo.ListByGroup(ctx, group.ID, false)
			if err != nil {
				return nil, err
			}
			applyKeyPriceRoutes(catalog, group.ModelAllowlist, routes)
		}
	}
	return catalog, nil
}

// Resolve the same winning route as dispatch for each endpoint. An any-route
// replaces account discovery for all endpoints, while a narrower route can
// coexist with the ordinary target on other endpoints.
func applyKeyPriceRoutes(catalog map[string][]keyPriceTarget, allowlist GroupModelAllowlist, routes []CompositeModelRoute) {
	if len(routes) == 0 {
		return
	}
	endpoints := map[string]bool{CompositeRouteEndpointAny: true}
	patterns := make([]string, 0, len(routes))
	for _, route := range routes {
		endpoints[normalizeCompositeRouteEndpoint(route.Endpoint)] = true
		pattern := strings.TrimSpace(route.PublicModel)
		if route.MatchType == CompositeRouteMatchPrefix {
			pattern += "*"
		}
		patterns = append(patterns, pattern)
	}
	for _, name := range allowlist.FilterForListing(patterns) {
		if name != "" && !strings.Contains(name, "*") {
			if _, exists := catalog[name]; !exists {
				catalog[name] = nil
			}
		}
	}
	for name, fallbacks := range catalog {
		var targets []keyPriceTarget
		for endpoint := range endpoints {
			route, ok := matchCompositeRoute(routes, name, endpoint)
			if !ok {
				continue
			}
			if endpoint == CompositeRouteEndpointAny {
				fallbacks = nil
			}
			target := keyPriceTarget{platform: route.TargetPlatform, model: forwardResultBillingModel(route.UpstreamModel, name)}
			if !slices.Contains(targets, target) {
				targets = append(targets, target)
			}
		}
		for _, target := range fallbacks {
			if !slices.Contains(targets, target) {
				targets = append(targets, target)
			}
		}
		catalog[name] = targets
	}
}

func (q *keyPriceQuery) priceForTarget(ctx context.Context, name string, target keyPriceTarget) (*KeyModelPrice, error) {
	s, group := q.gateway, q.key.Group
	ctx = WithResolvedTargetPlatform(ctx, target.platform)
	// Composite dispatch rewrites the request model before channel mapping.
	mapping, _ := s.ResolveChannelMappingAndRestrict(ctx, &group.ID, target.model)
	precheck := billingModelForRestriction(mapping.BillingModelSource, target.model, mapping.MappedModel)
	if precheck != "" && s.IsModelRestricted(ctx, group.ID, precheck) {
		return nil, nil
	}
	input := mapping.MappedModel
	variants := make(map[keyPriceVariant]*Account)
	add := func(account *Account) {
		billingModel := resolveAccountUpstreamModel(account, input)
		upstream := billingModel
		if domain.UsesOpenAIGateway(account.Platform) {
			upstream = resolveOpenAIAccountUpstreamModelForRequest(account, input, false)
			if account.IsOpenAIPassthroughEnabled() && !shouldForwardOpenAIResponsesViaRawChatCompletions(account) {
				billingModel = input
			}
		}
		if mapping.BillingModelSource == BillingModelSourceUpstream && s.IsModelRestricted(ctx, group.ID, upstream) {
			return
		}
		if tier, allowed := q.baseServiceTier(ctx, account, upstream); allowed {
			variants[keyPriceVariant{billingModel: billingModel, upstream: upstream, tier: tier}] = account
		}
	}
	matchedAccount := false
	for i := range q.accounts {
		account := &q.accounts[i]
		if (account.Platform == target.platform || mixedListingAccountAllowed(target.platform, account)) && account.IsModelSupported(input) {
			matchedAccount = true
			add(account)
		}
	}
	if !matchedAccount {
		// A published group/channel price card can exist before an account is attached.
		add(&Account{Platform: target.platform})
	}
	var quote *KeyModelPrice
	requested := target.model
	if group.Platform == PlatformComposite {
		requested = name
	}
	for v, account := range variants {
		fields := mapping.ToUsageFields(requested, v.upstream)
		next, err := q.priceForAccount(ctx, account, fields, input, v)
		if err != nil {
			return nil, err
		}
		quote = quote.commonWith(next)
	}
	if quote != nil {
		quote.Model = name
	}
	return quote, nil
}

// A quote assumes the caller omitted service_tier. Apply the forced tier,
// account entitlements, policy and Free Fast just as for an ordinary request.
func (q *keyPriceQuery) baseServiceTier(ctx context.Context, account *Account, model string) (string, bool) {
	if account.Platform != PlatformOpenAI {
		return "", true
	}
	tier := openAIGroupForcedServiceTier(ctx, account, model)
	match := tier
	if match == "" {
		match = OpenAIFastTierMissing
	}
	action, _ := evaluateOpenAIFastPolicyWithSettings(q.fastPolicy, q.key.UserID, account, model, match)
	if action == OpenAIFastPolicyActionForcePriority {
		tier = OpenAIFastTierPriority
	} else if tier != "" {
		switch action {
		case BetaPolicyActionBlock:
			return "", false
		case BetaPolicyActionFilter:
			tier = ""
		}
	}
	if groupBillsOpenAIFastAtStandard(q.key, account, tier) {
		tier = ""
	}
	return tier, true
}

func (q *keyPriceQuery) priceForAccount(ctx context.Context, account *Account, fields ChannelUsageFields, input string, v keyPriceVariant) (*KeyModelPrice, error) {
	s, group := q.gateway, q.key.Group
	resolve := func(model string) *ResolvedPricing {
		return s.resolver.Resolve(ctx, PricingInput{Model: model, GroupID: &group.ID, Group: group})
	}
	var candidates []string
	if domain.UsesOpenAIGateway(account.Platform) {
		result := &OpenAIForwardResult{Model: input, BillingModel: v.billingModel, UpstreamModel: v.upstream}
		candidates = s.billingService.openAIBillingModelCandidates(group, fields, result, resolve)
		if accountServesHostedModels(account) {
			candidates = dropUnpricedClaudeBillingCandidates(candidates, func(model string) bool {
				return hasExplicitChannelOrGroupRate(resolve(model))
			})
		}
	} else {
		result := &ForwardResult{Model: input, UpstreamModel: v.upstream}
		candidates = []string{s.recordUsageBillingModel(ctx, q.key, account, result, fields)}
	}
	quote := &KeyModelPrice{Model: fields.OriginalModel}
	imageOnly := false
	for _, billed := range candidates {
		if billed == "" {
			continue
		}
		resolved := resolve(billed)
		if resolved.Mode != BillingModeToken {
			return nil, nil
		}
		if s.resolver.GetIntervalPricing(resolved, 1) == nil {
			if catalog := s.billingService.pricingService; catalog != nil {
				if p := catalog.GetIdentifiedModelPricing(billed); p != nil && p.TokenPricingAbsent {
					imageOnly = true
				}
			}
			continue
		}
		if fields.BillingModelSource == BillingModelSourceResponse {
			return quote, nil
		}
		return q.tokenQuote(ctx, quote.Model, billed, v.tier, resolved)
	}
	if imageOnly {
		return nil, nil
	}
	return quote, nil
}

func (q *keyPriceQuery) tokenQuote(ctx context.Context, name, billed, serviceTier string, resolved *ResolvedPricing) (*KeyModelPrice, error) {
	// Probe inside the first context tier only, using the same cost calculation
	// as a request. Apply the key rate after probing to keep missing fields null
	// even when the key's multiplier is zero.
	one := 1
	tier, err := probeContextTier(contextSegment{max: &one}, resolved, func(tokens UsageTokens) (*CostBreakdown, error) {
		return q.gateway.billingService.CalculateTokenCostForRequest(TokenCostRequest{
			Ctx: ctx, Model: billed, Group: q.key.Group, Tokens: tokens, RateMultiplier: 1, PricingAt: q.at,
			ServiceTier: serviceTier, Resolver: q.gateway.resolver, Resolved: resolved,
		})
	})
	if err != nil {
		return nil, err
	}
	scale := func(price *float64) *float64 {
		if price == nil {
			return nil
		}
		value := roundContextPrice(*price * q.rate)
		return &value
	}
	return &KeyModelPrice{
		Model: name, InputPrice: scale(tier.Input), OutputPrice: scale(tier.Output),
		CacheWritePrice: scale(tier.CacheWrite), CacheReadPrice: scale(tier.CacheRead),
	}, nil
}
