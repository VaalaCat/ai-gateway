package protocol

import (
	"encoding/json"
	"slices"
	"strings"

	"github.com/VaalaCat/ai-gateway/internal/billing"
	"github.com/VaalaCat/ai-gateway/internal/models"
	"github.com/VaalaCat/ai-gateway/internal/pkg/agentauth"
	"github.com/VaalaCat/ai-gateway/internal/pkg/attemptproxy"
)

const (
	FullSyncMaxPageSize                  = 500
	AgentFullSyncSnapshotContractV1      = "agent_full_sync_v1"
	AgentCapabilitiesMaxCount            = 32
	AgentCapabilityMaxLength             = 64
	AgentAuthSigningKeysMaxCount         = 8
	AgentAuthKeyIDMaxLength              = 128
	AgentAuthAlgorithmEdDSA              = "EdDSA"
	AgentCapabilityTunnelV2              = "agent_tunnel_v2"
	AgentCapabilityForwardV1             = "agent_forward_ticket_v1"
	AgentCapabilityDirectTunnelV1        = "agent_direct_tunnel_v1"
	AgentCapabilityRelayHTTPPingV1       = "agent_relay_http_ping_v1"
	AgentCapabilityTokenRoutingV1        = "agent_token_routing_v1"
	AgentCapabilityGenericAPIExecutionV1 = "generic_api_execution_v1"
	AgentCapabilityGenericAPIWebSocketV1 = "generic_api_websocket_v1"
	MasterCapabilityGenericAPIUsageV1    = "generic_api_usage_v1"
)

type AuthBootstrapResponse struct {
	MasterInstanceID string                `json:"master_instance_id"`
	Capabilities     []string              `json:"capabilities"`
	SigningKeys      []agentauth.PublicKey `json:"signing_keys"`
}

type RelayTicketRequest struct {
	DesiredGeneration uint64 `json:"desired_generation"`
}

type OperationRequest struct {
	AgentID                   string `json:"agent_id"`
	Operation                 string `json:"operation"`
	TargetAgentID             string `json:"target_agent_id,omitempty"`
	RequestID                 string `json:"request_id,omitempty"`
	ExpectedEpoch             string `json:"expected_epoch"`
	ExpectedControlGeneration uint64 `json:"expected_control_generation,omitempty"`
	ExpectedRelayGeneration   uint64 `json:"expected_relay_generation,omitempty"`
}

type OperationAck struct {
	OperationID string `json:"operation_id"`
	State       string `json:"state"`
	SnapshotSeq uint64 `json:"snapshot_seq"`
}

type TicketResponse struct {
	Token     string `json:"token"`
	ExpiresAt int64  `json:"expires_at"`
}

type AgentCapabilitiesUpdate struct {
	AgentID      string   `json:"agent_id"`
	Capabilities []string `json:"capabilities"`
}

func NormalizeAgentCapabilities(capabilities []string) []string {
	if len(capabilities) == 0 {
		return nil
	}
	normalized := make([]string, 0, min(len(capabilities), AgentCapabilitiesMaxCount))
	for _, capability := range capabilities {
		capability = strings.TrimSpace(capability)
		if capability == "" || len(capability) > AgentCapabilityMaxLength {
			continue
		}
		index, found := slices.BinarySearch(normalized, capability)
		if found || len(normalized) == AgentCapabilitiesMaxCount && index == len(normalized) {
			continue
		}
		if len(normalized) < AgentCapabilitiesMaxCount {
			normalized = append(normalized, "")
			copy(normalized[index+1:], normalized[index:])
		} else {
			copy(normalized[index+1:], normalized[index:len(normalized)-1])
		}
		normalized[index] = capability
	}
	if len(normalized) == 0 {
		return nil
	}
	for i := range normalized {
		normalized[i] = strings.Clone(normalized[i])
	}
	return normalized
}

type SyncPushParams struct {
	Entity  string `json:"entity"`
	Action  string `json:"action"`
	Data    []byte `json:"data"`
	Version int64  `json:"version"`
}

type FullSyncRequest struct {
	Entity        string `json:"entity"`
	Page          int    `json:"page,omitempty"`
	PageSize      int    `json:"page_size"`
	AfterID       uint   `json:"after_id,omitempty"`
	SnapshotMaxID uint   `json:"snapshot_max_id,omitempty"`
	BaseVersion   int64  `json:"base_version,omitempty"`
}

type FullSyncResponse struct {
	Budget           *BudgetData `json:"budget,omitempty"`
	Items            []byte      `json:"items"`
	Total            int64       `json:"total"`
	Page             int         `json:"page,omitempty"`
	HasMore          bool        `json:"has_more"`
	Version          int64       `json:"version"`
	Keyset           bool        `json:"keyset,omitempty"`
	LastID           uint        `json:"last_id,omitempty"`
	SnapshotMaxID    uint        `json:"snapshot_max_id,omitempty"`
	BaseVersion      int64       `json:"base_version,omitempty"`
	SnapshotContract string      `json:"snapshot_contract,omitempty"`
}

type GetVersionResponse struct {
	Version int64 `json:"version"`
}

type ForceFullSyncResponse struct {
	Version    int64 `json:"version"`
	DurationMs int64 `json:"duration_ms"`
}

type UsageReport struct {
	AgentID     string          `json:"agent_id"`
	Logs        []UsageLogEntry `json:"logs,omitempty"`
	APIRequests []APIUsageEntry `json:"api_requests,omitempty"`
}

// ReportedUsage is the internal strongly typed queue item. Exactly one member
// must be non-nil; wire reports split the union back into their two arrays.
type ReportedUsage struct {
	LLM *UsageLogEntry `json:"llm,omitempty"`
	API *APIUsageEntry `json:"api,omitempty"`
}

func (usage ReportedUsage) Valid() bool {
	return (usage.LLM != nil) != (usage.API != nil) && usage.RequestID() != ""
}

func (usage ReportedUsage) RequestID() string {
	if usage.LLM != nil {
		return usage.LLM.RequestID
	}
	if usage.API != nil {
		return usage.API.RequestID
	}
	return ""
}

func (usage ReportedUsage) QueueID() string {
	if usage.LLM != nil {
		return "llm:" + usage.LLM.RequestID
	}
	if usage.API != nil {
		return "api:" + usage.API.RequestID
	}
	return ""
}

func (usage ReportedUsage) Timestamp() int64 {
	if usage.LLM != nil {
		return usage.LLM.Timestamp
	}
	if usage.API != nil {
		return usage.API.Timestamp
	}
	return 0
}

func (usage ReportedUsage) IsAPI() bool { return usage.API != nil && usage.LLM == nil }

type UsageLogEntry struct {
	RequestID             string  `json:"request_id"`
	UserID                uint    `json:"user_id"`
	GroupID               uint    `json:"group_id"`
	TokenID               uint    `json:"token_id"`
	ChannelID             uint    `json:"channel_id"`
	PrivateChannelID      uint    `json:"private_channel_id"`
	OwnerType             string  `json:"owner_type"`
	ModelName             string  `json:"model_name"`
	PromptTokens          int     `json:"prompt_tokens"`
	CompletionTokens      int     `json:"completion_tokens"`
	IsStream              bool    `json:"is_stream"`
	Duration              int     `json:"duration"`
	ClientIP              string  `json:"client_ip"`
	Timestamp             int64   `json:"timestamp"`
	StartedAt             int64   `json:"started_at"`
	ProviderDispatchKnown bool    `json:"provider_dispatch_known"`
	ProviderDispatched    bool    `json:"provider_dispatched"`
	ExecutionAgentID      *string `json:"execution_agent_id,omitempty"`
	RouteSourceAgentID    string  `json:"route_source_agent_id,omitempty"`
	AgentRouteID          uint    `json:"agent_route_id,omitempty"`
	AgentRoutePath        string  `json:"agent_route_path,omitempty"`

	// Enhanced logging fields
	TokenName        string `json:"token_name"`
	UpstreamModel    string `json:"upstream_model"`
	FirstResponseMs  int    `json:"first_response_ms"`
	CacheReadTokens  int    `json:"cache_read_tokens"`
	CacheWriteTokens int    `json:"cache_write_tokens"`
	InboundProtocol  string `json:"inbound_protocol"`
	OutboundProtocol string `json:"outbound_protocol"`
	UseLegacy        bool   `json:"use_legacy"`
	Status           int    `json:"status"`
	ErrorMessage     string `json:"error_message,omitempty"`
	TraceData        string `json:"trace_data,omitempty"`
	Other            string `json:"other"`
	TokenSource      string `json:"token_source,omitempty"`
	RoutingName      string `json:"routing_name,omitempty"`

	TraceRetentionStatus models.TraceRetentionStatus `json:"trace_retention_status,omitempty"`

	// Channel affinity（渠道缓存粘性）
	AffinityStatus   string `json:"affinity_status,omitempty"` // "hit" | "fallback" | "none" | ""
	AffinityRecorded bool   `json:"affinity_recorded,omitempty"`

	ErrorStage         string `json:"error_stage,omitempty"`
	InboundDecodeMs    int    `json:"inbound_decode_ms,omitempty"`
	OutboundEncodeMs   int    `json:"outbound_encode_ms,omitempty"`
	UpstreamDispatchMs int    `json:"upstream_dispatch_ms,omitempty"`
	UpstreamDecodeMs   int    `json:"upstream_decode_ms,omitempty"`
	ClientEncodeMs     int    `json:"client_encode_ms,omitempty"`

	// PriceRatio 是 relay 选中的公共 channel 在请求时刻的计费倍率快照。
	// 零值 0(旧 agent 未发 / channel 未配)= 原价,settler 归一到 1.0。
	PriceRatio float64 `json:"price_ratio,omitempty"`

	// Free 是 relay 选中的公共 channel 在请求时刻的"免费渠道"标记快照。
	// private 行不填,保持 false。settler 见 true 则四桶成本清零。
	Free bool `json:"free,omitempty"`

	// FallbackChain 是本次请求的候选链路（每候选一条）；空表示无链路信息。
	FallbackChain []models.AttemptRecord `json:"fallback_chain,omitempty"`
	// AttemptTraces 是逐候选 mask 过的 header/body trace，index 对应 FallbackChain 的 Seq-1。
	// AttemptIndex assigned by settler from slice order until Task 5 adds the field.
	AttemptTraces []models.UsageLogTrace `json:"attempt_traces,omitempty"`

	// 限流决策（请求级 limiter）：Decision/WaitMs/Reason 标量 + Hits 命中明细。
	// 无命中时全为零值/空，omitempty 不上报。
	RateLimitDecision string                `json:"rate_limit_decision,omitempty"`
	RateLimitWaitMs   int                   `json:"rate_limit_wait_ms,omitempty"`
	RateLimitReason   string                `json:"rate_limit_reason,omitempty"`
	RateLimitHits     []models.RateLimitHit `json:"rate_limit_hits,omitempty"`

	// AutoDisableTriggers is internal Agent-to-Master transport state.
	AutoDisableTriggers []attemptproxy.ChannelAutoDisableTrigger `json:"auto_disable_triggers,omitempty"`
}

// BillingStartedAt 读取入口起点，旧消息使用日志时间。
func (e UsageLogEntry) BillingStartedAt() int64 {
	// 1. 优先使用入口记录的 Unix 秒。
	if e.StartedAt != 0 {
		return e.StartedAt
	}
	return e.Timestamp
}

// BillingUsage 将上报用量转为结算输入。
func (e UsageLogEntry) BillingUsage() billing.Usage {
	// 1. 新消息按发送标记结算。旧消息只有实际用量才能恢复计价，不补记调用次数。
	u := billing.Usage{
		Dispatched:       e.ProviderDispatched,
		PromptTokens:     int64(e.PromptTokens),
		CompletionTokens: int64(e.CompletionTokens),
		CacheReadTokens:  int64(e.CacheReadTokens),
		CacheWriteTokens: int64(e.CacheWriteTokens),
	}
	if !e.ProviderDispatchKnown {
		u.Dispatched = u.PromptTokens > 0 || u.CompletionTokens > 0 || u.CacheReadTokens > 0 || u.CacheWriteTokens > 0
		u.SkipCallCount = u.Dispatched
	}
	return u
}

type HeartbeatParams struct {
	Uptime               int64         `json:"uptime"`
	CachedTokens         int           `json:"cached_tokens"`
	CachedChannels       int           `json:"cached_channels"`
	CachedModels         int           `json:"cached_models"`
	CachedGlobalRoutings int           `json:"cached_global_routings"`
	CachedUserRoutings   int           `json:"cached_user_routings"`
	ActiveConnections    int           `json:"active_connections"`
	Version              int64         `json:"version"`
	PendingUsage         int           `json:"pending_usage,omitempty"`
	Capabilities         []string      `json:"capabilities,omitempty"`
	Relay                *RelayRuntime `json:"relay,omitempty"`

	HTTPAddresses json.RawMessage `json:"http_addresses,omitempty"`
	Tags          string          `json:"tags,omitempty"`
	ProxyURL      string          `json:"proxy_url,omitempty"`
	ListenPort    int             `json:"listen_port,omitempty"`

	CacheStats map[string]CacheEntityStats `json:"cache_stats,omitempty"`
}

type RelayDesiredRuntime struct {
	Mode              string `json:"mode"`
	ConfiguredURI     string `json:"configured_uri"`
	EffectiveURI      string `json:"effective_uri"`
	DesiredGeneration uint64 `json:"desired_generation"`
}

type RelayActiveRuntime struct {
	URI               string `json:"uri"`
	ActiveGeneration  uint64 `json:"active_generation"`
	SessionGeneration uint64 `json:"session_generation"`
	ConnectedAt       int64  `json:"connected_at"`
	Streams           int    `json:"streams"`
	RetryAt           int64  `json:"retry_at"`
}

type RelayRuntime struct {
	Support             string              `json:"support"`
	Config              string              `json:"config"`
	Availability        string              `json:"availability"`
	AcceptingNewStreams bool                `json:"accepting_new_streams"`
	Convergence         string              `json:"convergence"`
	Desired             RelayDesiredRuntime `json:"desired"`
	Active              RelayActiveRuntime  `json:"active"`
	LastError           string              `json:"last_error,omitempty"`
	RecentErrors        []RelayRecentError  `json:"recent_errors,omitempty"`
}

type RelayRecentError struct {
	Code       string `json:"code"`
	Stage      string `json:"stage"`
	Message    string `json:"message"`
	OccurredAt int64  `json:"occurred_at"`
	Count      uint64 `json:"count"`
}

// CacheEntityStats 是单个实体缓存的运行统计。
// LRU 模式实体上报全字段；Full 模式实体仅 Size 有意义、其他字段为 0。
type CacheEntityStats struct {
	Kind          string           `json:"kind,omitempty"` // "lru" | "index"；旧 agent 上报空串，前端按 lru 兜底
	Hits          int64            `json:"hits"`
	Misses        int64            `json:"misses"`
	Evictions     int64            `json:"evictions"`
	NegativeHits  int64            `json:"negative_hits"`
	LoadErrors    int64            `json:"load_errors"`
	Invalidations int64            `json:"invalidations"`
	Size          int              `json:"size"`
	Capacity      int              `json:"capacity"`
	Extra         map[string]int64 `json:"extra,omitempty"` // 索引细分，如 {"limiters":12,"bindings":30}
}

// LimiterBucketStat 是一个 (限流器,桶) 的实时仪表读数。agent 采样 + join 规则元数据后上报。
type LimiterBucketStat struct {
	LimiterID   uint   `json:"limiter_id"`
	Name        string `json:"name"`
	Bucket      string `json:"bucket"`
	Metric      string `json:"metric"` // concurrency | rate
	KeyBy       string `json:"key_by"`
	Occupied    int64  `json:"occupied"` // 并发:当前占用; 速率:当前窗口已用
	Capacity    int64  `json:"capacity"`
	Waiters     int64  `json:"waiters"`
	WindowEndMs int64  `json:"window_end_ms"` // 速率桶本窗口复位时刻(unix ms);并发为 0
}

// FetchEntityRequest 是 sync.fetchEntity 的入参。
// Entity 取 events.Entity* 常量；Key 由各实体 handler 解读
// （token: API key 字符串；user: id 字符串）。
type FetchEntityRequest struct {
	Entity string `json:"entity"`
	Key    string `json:"key"`
}

// FetchEntityResponse 是 sync.fetchEntity 的响应。
// Found=false 表示 master 也未查到；调用方应进入负缓存。
// Side 是可选旁路负载（如 token 响应附带的 SyncedUser），由 agent 端 fetcher 解读。
type FetchEntityResponse struct {
	Found bool            `json:"found"`
	Data  json.RawMessage `json:"data,omitempty"`
	Side  json.RawMessage `json:"side,omitempty"`
}
