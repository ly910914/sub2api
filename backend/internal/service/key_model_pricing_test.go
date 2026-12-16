//go:build unit

package service

import (
	"context"
	"testing"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/config"
	"github.com/stretchr/testify/require"
)

func TestKeyModelPricingGroupCatalog(t *testing.T) {
	const gid = int64(100)
	at := time.Date(2026, 12, 15, 12, 0, 0, 0, time.UTC)
	catalog := mustCatalogFromJSON(`{
		"catalog-model":{"input_cost_per_token":0,"output_cost_per_token":0.000005,"cache_read_input_token_cost":0},
		"image-only":{"output_cost_per_image":0.05}
	}`)
	repo := &mockChannelRepository{
		listAllFn: func(context.Context) ([]Channel, error) {
			return []Channel{{ID: 1, Status: StatusActive, GroupIDs: []int64{gid},
				ModelMapping: map[string]map[string]string{PlatformOpenAI: {"alias": "channel-target"}},
				ModelPricing: []ChannelModelPricing{
					{Platform: PlatformOpenAI, Models: []string{"channel-target"}, Intervals: []PricingInterval{
						{MaxTokens: testPtrInt(2), InputPrice: testPtrFloat64(4e-6), CacheWritePrice: testPtrFloat64(1e-6), CacheReadPrice: testPtrFloat64(0)},
						{MinTokens: 2, InputPrice: testPtrFloat64(12e-6)},
					}, TimePricing: &ChannelTimePricing{Timezone: "UTC", Periods: []ChannelTimePricingPeriod{
						{StartTime: "11:00", EndTime: "13:00", Multiplier: 2},
					}}},
					{Platform: PlatformOpenAI, Models: []string{"group-model"}, OutputPrice: testPtrFloat64(90e-6)},
					{Platform: PlatformOpenAI, Models: []string{"paid-by-image"}, BillingMode: BillingModeImage, PerRequestPrice: testPtrFloat64(1)},
					{Platform: PlatformGemini, Models: []string{"other-platform"}, InputPrice: testPtrFloat64(2)},
				},
			}, {ID: 2, Status: StatusActive, GroupIDs: []int64{999}, ModelPricing: []ChannelModelPricing{
				{Platform: PlatformOpenAI, Models: []string{"other-private-model"}, InputPrice: testPtrFloat64(3)},
			}}}, nil
		},
		getGroupPlatformsFn: func(context.Context, []int64) (map[int64]string, error) {
			return map[int64]string{gid: PlatformOpenAI, 999: PlatformOpenAI}, nil
		},
	}
	channel := NewChannelService(repo, nil, nil, nil, nil)
	billing := NewBillingService(&config.Config{}, catalog)
	svc := &GatewayService{billingService: billing, resolver: NewModelPricingResolver(channel, billing), channelService: channel,
		accountRepo: codexModelsVisibilityAccountRepo{byGroup: map[int64][]Account{
			gid: {{Platform: PlatformOpenAI, Credentials: map[string]any{"model_mapping": map[string]any{
				"catalog-model": "catalog-model", "unpriced": "unpriced", "image-only": "image-only", "glm-4.5-flash": "glm-4.5-flash",
			}}}},
			999: {{Platform: PlatformOpenAI, Credentials: map[string]any{"model_mapping": map[string]any{"other-account": "other-account"}}}},
		}},
	}
	group := &Group{ID: gid, Platform: PlatformOpenAI, LongContextPricingEnabled: true,
		ModelPricing: []ChannelModelPricing{{Models: []string{"group-model"}, OutputPrice: testPtrFloat64(8e-6)}},
	}
	key := &APIKey{Group: group}
	prices, err := svc.KeyModelPricing(context.Background(), key, 0.5, at)
	require.NoError(t, err)
	byName := map[string]KeyModelPrice{}
	for _, p := range prices {
		byName[p.Model] = p
	}
	require.Equal(t, KeyModelPrice{Model: "alias", InputPrice: testPtrFloat64(4e-6), CacheWritePrice: testPtrFloat64(1e-6), CacheReadPrice: testPtrFloat64(0)}, byName["alias"])
	require.Equal(t, KeyModelPrice{Model: "catalog-model", InputPrice: testPtrFloat64(0), OutputPrice: testPtrFloat64(2.5e-6), CacheReadPrice: testPtrFloat64(0)}, byName["catalog-model"])
	require.Equal(t, KeyModelPrice{Model: "group-model", OutputPrice: testPtrFloat64(4e-6)}, byName["group-model"])
	require.Equal(t, KeyModelPrice{Model: "unpriced"}, byName["unpriced"])
	require.Equal(t, KeyModelPrice{Model: "glm-4.5-flash", InputPrice: testPtrFloat64(0), OutputPrice: testPtrFloat64(0)}, byName["glm-4.5-flash"])
	for _, excluded := range []string{"other-platform", "other-private-model", "other-account", "paid-by-image", "image-only"} {
		require.NotContains(t, byName, excluded)
	}
	group.ModelAllowlist = GroupModelAllowlist{Enabled: true, Models: []string{"alias", "group-*"}}
	free, err := svc.KeyModelPricing(context.Background(), key, 0, at)
	require.NoError(t, err)
	require.Equal(t, []KeyModelPrice{
		{Model: "alias", InputPrice: testPtrFloat64(0), CacheWritePrice: testPtrFloat64(0), CacheReadPrice: testPtrFloat64(0)},
		{Model: "group-model", OutputPrice: testPtrFloat64(0)},
	}, free)

	group.ModelAllowlist.Models = nil
	empty, err := svc.KeyModelPricing(context.Background(), key, 1, at)
	require.NoError(t, err)
	require.Equal(t, []KeyModelPrice{}, empty)
}

func TestKeyModelPricingCompositeRoutesAndAccountAliases(t *testing.T) {
	const gid = int64(7)
	group := &Group{ID: gid, Platform: PlatformComposite, ModelAllowlist: GroupModelAllowlist{
		Enabled: true, Models: []string{"alias", "by-endpoint", "pool-alias", "prefix-item", "prefix-only"},
	}}
	billing := NewBillingService(&config.Config{}, mustCatalogFromJSON(`{
		"target-a":{"input_cost_per_token":0.000003,"output_cost_per_token":0.000005},
		"target-b":{"input_cost_per_token":0.000009,"output_cost_per_token":0.000005}
	}`))
	svc := &GatewayService{billingService: billing, resolver: NewModelPricingResolver(nil, billing),
		accountRepo: codexModelsVisibilityAccountRepo{byGroup: map[int64][]Account{gid: {
			{Platform: PlatformOpenAI, Credentials: map[string]any{"model_mapping": map[string]any{
				"alias": "target-b", "prefix-item": "target-b", "pool-alias": "target-b",
			}}},
			{Platform: PlatformOpenAI, Credentials: map[string]any{"model_mapping": map[string]any{"pool-alias": "target-a"}}},
		}}},
	}
	route := func(name, match, endpoint, target string) CompositeModelRoute {
		return CompositeModelRoute{GroupID: gid, Enabled: true, PublicModel: name, MatchType: match, Endpoint: endpoint, TargetPlatform: PlatformOpenAI, UpstreamModel: target}
	}
	svc.compositeResolver = NewCompositeRouteResolver(compositeRouteRepoStub{routes: []CompositeModelRoute{
		route("alias", CompositeRouteMatchExact, CompositeRouteEndpointAny, "target-a"),
		route("prefix-", CompositeRouteMatchPrefix, CompositeRouteEndpointAny, "target-a"),
		route("by-endpoint", CompositeRouteMatchExact, CompositeRouteEndpointAny, "target-a"),
		route("by-endpoint", CompositeRouteMatchExact, CompositeRouteEndpointResponses, "target-b"),
	}})
	prices, err := svc.KeyModelPricing(context.Background(), &APIKey{Group: group}, 1, time.Now())
	require.NoError(t, err)
	require.Equal(t, []KeyModelPrice{
		{Model: "alias", InputPrice: testPtrFloat64(3e-6), OutputPrice: testPtrFloat64(5e-6)},
		{Model: "by-endpoint", OutputPrice: testPtrFloat64(5e-6)},
		{Model: "pool-alias", OutputPrice: testPtrFloat64(5e-6)},
		{Model: "prefix-item", InputPrice: testPtrFloat64(3e-6), OutputPrice: testPtrFloat64(5e-6)},
		{Model: "prefix-only", InputPrice: testPtrFloat64(3e-6), OutputPrice: testPtrFloat64(5e-6)},
	}, prices)
}

func TestKeyModelPricingForcedServiceTier(t *testing.T) {
	const model = "gpt-6.2-sol"
	group := &Group{ID: 11, Platform: PlatformOpenAI, Status: StatusActive, Hydrated: true,
		ForceOpenAIFast: true, ModelAllowlist: GroupModelAllowlist{Enabled: true, Models: []string{"public"}},
		ModelPricing: []ChannelModelPricing{{Models: []string{model}, InputPrice: testPtrFloat64(4e-6),
			FastMultiplier: testPtrFloat64(3), UltrafastMultiplier: testPtrFloat64(5)}},
	}
	billing := NewBillingService(&config.Config{}, nil)
	account := Account{Platform: PlatformOpenAI, Type: AccountTypeAPIKey,
		Credentials: map[string]any{"model_mapping": map[string]any{"public": model}},
	}
	accounts := map[int64][]Account{group.ID: {account}}
	svc := &GatewayService{billingService: billing, resolver: NewModelPricingResolver(nil, billing),
		accountRepo: codexModelsVisibilityAccountRepo{byGroup: accounts},
	}
	inputPrice := func() *float64 {
		t.Helper()
		prices, err := svc.KeyModelPricing(context.Background(), &APIKey{Group: group}, 0.5, time.Now())
		require.NoError(t, err)
		require.Len(t, prices, 1)
		require.Equal(t, "public", prices[0].Model)
		return prices[0].InputPrice
	}
	require.Equal(t, testPtrFloat64(6e-6), inputPrice())
	group.FreeOpenAIFast = true
	require.Equal(t, testPtrFloat64(2e-6), inputPrice())
	group.ForceOpenAIUltrafast = true
	require.Equal(t, testPtrFloat64(10e-6), inputPrice())
	account.Type = AccountTypeOAuth // no Ultrafast entitlement for this credential
	accounts[group.ID] = append(accounts[group.ID], account)
	require.Nil(t, inputPrice())
}

func TestKeyModelPricingAnthropicLongContextAlias(t *testing.T) {
	group := &Group{ID: 45, Platform: PlatformAnthropic,
		ModelAllowlist: GroupModelAllowlist{Enabled: true, Models: []string{"public[1m]"}},
		ModelPricing:   []ChannelModelPricing{{Models: []string{"public"}, CacheReadPrice: testPtrFloat64(2e-6)}},
	}
	account := Account{Platform: PlatformAnthropic, Credentials: map[string]any{"model_mapping": map[string]any{"public": "provider-model"}}}
	account.SetUpstreamModelMetadataSnapshot(UpstreamModelMetadataSnapshot{Models: map[string]UpstreamModelMetadata{
		"provider-model": {ContextWindow: 1_000_000},
	}})
	billing := NewBillingService(&config.Config{}, nil)
	svc := &GatewayService{billingService: billing, resolver: NewModelPricingResolver(nil, billing),
		accountRepo: codexModelsVisibilityAccountRepo{byGroup: map[int64][]Account{group.ID: {account}}},
	}
	prices, err := svc.KeyModelPricing(context.Background(), &APIKey{Group: group}, 0.5, time.Now())
	require.NoError(t, err)
	require.Equal(t, []KeyModelPrice{{Model: "public[1m]", CacheReadPrice: testPtrFloat64(1e-6)}}, prices)
}
