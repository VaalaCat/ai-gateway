export type ChartTopN = 5 | 10 | 20;
export type TrendStat = "avg" | "p95" | "p5";

export interface DataStatus {
  log_db: "available" | "unavailable";
}

export interface ChannelDisableState {
  tripped?: boolean;
  reason?: string;
  auto_recover?: boolean;
  tripped_at?: number;
}

export interface User {
  id: number;
  username: string;
  email?: string;
  display_name?: string;
  avatar_url?: string;
  role: number;
  status: number;
  quota: number;
  used_quota: number;
  created_at: number;
  updated_at: number;
  group_id?: number;
  group_name?: string;
}

export type TokenTraceMode = "full" | "headers";
export type APIRoleMode = "inherit" | "explicit";

export interface Token {
  id: number;
  user_id: number;
	owner_username?: string;
  key: string;
  name: string;
  status: number;
  expired_at: number;
  models: string;
  template_id?: number;
  trace_enabled: boolean;
  trace_mode: TokenTraceMode;
  api_role_mode?: APIRoleMode;
  byok_only?: boolean;
  created_at: number;
  updated_at: number;
  allowed_channel_ids?: number[];
}

export interface AuthType {
  header: string;
  value: string;
}

export type ChannelAuthProtocol = "chat_completions" | "responses" | "messages" | "generate_content";

export interface ChannelAuth {
  default?: AuthType | null;
  protocols?: Partial<Record<ChannelAuthProtocol, AuthType>>;
}

export interface Channel {
  id: number;
  name: string;
  public_display_name?: string;
  type: number;
  key: string;
  base_url: string;
  models: string;
  model_mapping: string;
  weight: number;
  priority: number;
  status: number;
  setting: string;
  organization: string;
  api_version: string;
  tag: string;
  remark: string;
  test_model: string;
  auto_ban: number;
  status_code_mapping: string;
  param_override: string;
  header_override: string;
  auth?: ChannelAuth;
  other_settings: string;
  supported_api_types: string;
  endpoints: string;
  passthrough_enabled: boolean;
  use_legacy_adaptor: boolean;
  system_prompt: string;
  proxy_url: string;
  role_mapping: string;
  system_prompt_in_input?: boolean;
  disable_keepalive?: boolean;
  price_ratio?: number;
  free?: boolean;
  affinity?: {
    enabled?: boolean;
    ttl_sec?: number;
  };
  resilience?: {
    max_retries?: number;
    backoff_base_ms?: number;
    backoff_max_ms?: number;
    breaker_threshold?: number;
    breaker_cooldown_ms?: number;
    breaker_enabled?: boolean;
  };
  limit?: {
    disable_at?: number;
    rules?: Array<{
      metric: "calls" | "cost";
      window: "lifetime" | "daily" | "weekly" | "monthly" | "rolling_days";
      days?: number;
      threshold: number;
      cost_basis?: "raw" | "billed";
    }>;
  };
  limit_state?: ChannelDisableState;
  auto_ban_state?: ChannelDisableState;
  created_at: number;
  updated_at: number;
}

export interface BatchEditableChannelFields {
  auth: ChannelAuth;
  status: number;
  public_display_name: string;
  type: number;
  key: string;
  base_url: string;
  models: string;
  model_mapping: string;
  weight: number;
  priority: number;
  use_legacy_adaptor: boolean;
  supported_api_types: string;
  endpoints: string;
  passthrough_enabled: boolean;
  system_prompt: string;
  system_prompt_in_input: boolean;
  role_mapping: string;
  proxy_url: string;
  param_override: string;
  header_override: string;
  tag: string;
  remark: string;
  setting: string;
  organization: string;
  api_version: string;
  test_model: string;
  auto_ban: number;
  status_code_mapping: string;
  other_settings: string;
  resilience: NonNullable<Channel["resilience"]>;
  price_ratio: number;
  free: boolean;
  limit: NonNullable<Channel["limit"]>;
  affinity: NonNullable<Channel["affinity"]>;
  disable_keepalive: boolean;
}

export type NonEmptyPartial<T extends object> = {
  [K in keyof T]-?: Pick<Required<T>, K> & Partial<Omit<T, K>>;
}[keyof T];

export interface BatchEditChannelRequest {
  ids: number[];
  fields: NonEmptyPartial<BatchEditableChannelFields>;
}

export interface BatchEditChannelResponse {
  updated_count: number;
  updated_ids: number[];
}

export interface ChannelTypeMeta {
  id: number;
  name: string;
  i18n_key: string;
}

export interface ChannelSettings {
  force_format?: boolean;
  thinking_to_content?: boolean;
  proxy?: string;
  pass_through_body_enabled?: boolean;
  system_prompt?: string;
  system_prompt_override?: boolean;
}

export type BuiltinToolFallbackPolicy = "drop" | "error" | "passthrough" | "function";

export interface ChannelOtherSettings {
  azure_responses_version?: string;
  vertex_key_type?: string;
  openrouter_enterprise?: boolean | null;
  claude_beta_query?: boolean;
  allow_service_tier?: boolean;
  allow_inference_geo?: boolean;
  allow_safety_identifier?: boolean;
  inline_image_url?: boolean;
  disable_store?: boolean;
  allow_include_obfuscation?: boolean;
  aws_key_type?: string;
  builtin_tool_fallback?: BuiltinToolFallbackPolicy;
  protocol_override?: {
    openai_chat?: 'openai_chat' | 'openai_responses' | 'claude' | 'gemini' | 'auto';
    openai_responses?: 'openai_chat' | 'openai_responses' | 'claude' | 'gemini' | 'auto';
    claude?: 'openai_chat' | 'openai_responses' | 'claude' | 'gemini' | 'auto';
  };
  model_protocol_override?: Array<{
    model: string;
    overrides: Partial<Record<
      'openai_chat' | 'openai_responses' | 'claude' | '*',
      'openai_chat' | 'openai_responses' | 'claude' | 'gemini' | 'auto'
    >>;
  }>;
  model_thinking_passthrough?: Array<{
    model_pattern: string;
    send_back_thinking: boolean;
  }>;
  model_gemini_generation?: Array<{
    model_pattern: string;
    mode: "level" | "budget";
    mappings?: Array<{ from: string; to: string }>;
  }>;
  model_tool_schema_compatibility?: Array<{
    model_pattern: string;
    profile: "gemini_compat" | "none";
    signature_fallback?: "none" | "gemini";
  }>;
}

export interface ModelMetadata {
  display_name: string;
  description: string;
  provider: string;
  input_modalities: string[];
  output_modalities: string[];
  context_length: number;
  max_output_tokens: number;
  supported_parameters: string[];
  tool_calling: boolean;
  structured_output: boolean;
  reasoning: boolean;
  prompt_cache: boolean;
}

export type ModelMetadataOverride = Partial<ModelMetadata>;

export interface ModelConfig {
  id: number;
  model_name: string;
  input_price: number;
  output_price: number;
  cache_read_price: number;
  cache_write_price: number;
  status: number;
  synced_metadata: ModelMetadata;
  metadata_override: ModelMetadataOverride;
  created_at: number;
  updated_at: number;
}

export interface AgentAddress {
  url: string;
  tag: string;
}

export type ControlState = "connected" | "disconnected";
export type ControlHealth = "healthy" | "degraded" | "unknown";
export type RelaySupport = "supported" | "unsupported";
export type RelayConfigState = "configured" | "not_configured" | "disabled";
export type RelayAvailability = "ready" | "draining" | "unavailable";
export type RelayConvergence = "converged" | "applying" | "degraded";
export type RelayMode = "inherit" | "custom" | "disabled";
export interface AgentTransportPolicy {
  direct_inbound_enabled: boolean;
  direct_outbound_enabled: boolean;
  relay_inbound_enabled: boolean;
  relay_outbound_enabled: boolean;
}
export type DirectNetwork =
  | "unknown"
  | "checking"
  | "reachable"
  | "degraded"
  | "unreachable"
  | "stale";
export type DirectIdentity =
  | "unknown"
  | "verified"
  | "mismatch"
  | "invalid_response";
export type AgentOperation =
  | "full_sync"
  | "probe"
  | "relay_reconnect"
  | "relay_drain"
  | "relay_disconnect"
  | "direct_circuit_reset"
  | "interrupt";

export interface RecentConnectionError {
  code: string;
  stage: string;
  message: string;
  occurred_at: number;
  count: number;
}

export interface RouteFailureDiagnostic {
  request_id: string;
  source_agent_id: string;
  target_agent_id: string;
  route_id: number;
  path_kind: string;
  stage: string;
  commit_state: string;
  reason_code: string;
  occurred_at: number;
}

export interface ControlSnapshot {
  state: ControlState;
  health: ControlHealth;
  reason_codes: string[];
  session_generation: number;
  connected_at: number;
  heartbeat_at: number;
  runtime_reported_at: number;
  last_seen: number;
}

export interface RelayDesiredSnapshot {
  mode: RelayMode;
  configured_uri: string;
  effective_uri: string;
  desired_generation: number;
}

export interface RelayActiveSnapshot {
  uri: string;
  active_generation: number;
  session_generation: number;
  connected_at: number;
  streams: number;
  retry_at: number;
}

export interface RelaySnapshot {
  support: RelaySupport;
  config: RelayConfigState;
  availability: RelayAvailability;
  accepting_new_streams: boolean;
  convergence: RelayConvergence;
  desired: RelayDesiredSnapshot;
  active: RelayActiveSnapshot;
  recent_errors: RecentConnectionError[];
}

export interface RelaySummary {
  support: RelaySupport;
  config: RelayConfigState;
  availability: RelayAvailability;
  accepting_new_streams: boolean;
  convergence: RelayConvergence;
  streams: number;
}

export interface DirectSummary {
  state: DirectNetwork | "disabled";
  disabled: number;
  reachable: number;
  degraded: number;
  unreachable: number;
  stale: number;
  total: number;
}

export interface DirectTargetSnapshot {
  target_agent_id: string;
  target_name: string;
  addresses: AgentAddress[];
  network: DirectNetwork;
  identity: DirectIdentity;
  eligible: boolean;
  checking: boolean;
  probe_generation: number;
  address_fingerprint: string;
  checked_at: number;
  latency_ms: number;
  last_error?: RecentConnectionError | null;
  recent_errors: RecentConnectionError[];
}

export type DirectPathState =
  | "disabled"
  | "unsupported"
  | "checking"
  | "reachable"
  | "degraded"
  | "unreachable"
  | "unknown"
  | "stale";

export type RelayPathState =
  | "disabled"
  | "checking"
  | "reachable"
  | "unreachable"
  | "unavailable"
  | "unknown"
  | "unsupported"
  | "stale";

export interface RelayPathSummary {
  state: RelayPathState | "degraded";
  disabled: number;
  reachable: number;
  unreachable: number;
  unavailable: number;
  unknown: number;
  unsupported: number;
  stale: number;
  total: number;
}

export interface RouteDirectTargetSnapshot {
  state: DirectPathState;
  policy_reason?: string;
  addresses: AgentAddress[];
  network: DirectNetwork;
  identity: DirectIdentity;
  eligible: boolean;
  checking: boolean;
  probe_generation: number;
  address_fingerprint: string;
  checked_at: number;
  latency_ms: number;
  last_error?: RecentConnectionError | null;
}

export interface RouteRelayTargetSnapshot {
  target_agent_id: string;
  target_name: string;
  state: RelayPathState;
  policy_reason?: string;
  stage?: "open" | "commit" | "response";
  checking: boolean;
  probe_generation: number;
  relay_fingerprint: string;
  source_relay_generation: number;
  target_relay_generation: number;
  checked_at: number;
  latency_ms: number;
  last_error?: RecentConnectionError | null;
}

export interface RouteTargetSnapshot {
  target_agent_id: string;
  target_name: string;
  direct: RouteDirectTargetSnapshot;
  relay: RouteRelayTargetSnapshot;
}

export interface RouteTargetSummaries {
  direct: DirectSummary;
  relay: RelayPathSummary;
}

export interface OperationStatus {
  operation: AgentOperation;
  allowed: boolean;
  denial_code?: string;
}

export interface TransportDirectionSnapshot {
  configured: boolean;
  effective: boolean;
  reason_code?: string;
}

export interface AgentTransportPolicySnapshot {
  direct_inbound: TransportDirectionSnapshot;
  direct_outbound: TransportDirectionSnapshot;
  relay_inbound: TransportDirectionSnapshot;
  relay_outbound: TransportDirectionSnapshot;
}

export interface ConnectionSnapshot {
  version: "v1";
  snapshot_epoch: string;
  snapshot_seq: number;
  observed_at: number;
  agent_id: string;
  admin_status: number;
  transport_policy: AgentTransportPolicySnapshot;
  control: ControlSnapshot;
  relay: RelaySnapshot;
  direct: {
    generation?: number;
    summary: DirectSummary;
    targets?: Record<string, DirectTargetSnapshot>;
  };
  target_summaries: RouteTargetSummaries;
  allowed_operations: OperationStatus[];
}

export interface ConnectionSummary {
  version: "v1";
  snapshot_epoch: string;
  snapshot_seq: number;
  observed_at: number;
  transport_policy: AgentTransportPolicySnapshot;
  control: ControlSnapshot;
  relay: RelaySummary;
  direct: DirectSummary;
  targets: RouteTargetSummaries;
}

export interface RouteTargetsPage {
  snapshot_epoch: string;
  snapshot_seq: number;
  observed_at: number;
  summaries: RouteTargetSummaries;
  data: RouteTargetSnapshot[];
  next_cursor?: string;
  limit: number;
}

export interface ProbeScope {
  kind: "all_enabled" | "tag" | "targets";
  tag?: string;
  target_agent_ids?: string[];
}

export interface ProbeAck {
  probe_id: string;
  probe_generation: number;
  scope: ProbeScope;
  state: "queued";
  target_total: number;
  snapshot_seq: number;
}

export interface ManualProbeProgress {
  probe_id: string;
  state: "queued" | "running" | "completed" | "failed" | "cancelled";
  target_total: number;
  remaining: number;
  started_at?: number;
  completed_at?: number;
}

export interface OperationAck {
  operation_id: string;
  state: "accepted";
  snapshot_seq: number;
}

export interface AgentOperationRequest {
  target_agent_id?: string;
  request_id?: string;
  expected_epoch: string;
  expected_control_generation?: number;
  expected_relay_generation?: number;
}

export interface ConnectionDiagnostics {
  snapshot_epoch: string;
  snapshot_seq: number;
  observed_at: number;
  control: ControlSnapshot & { recent_errors: RecentConnectionError[] };
  relay: RelaySnapshot;
  direct: {
    summary: DirectSummary;
    recent_errors: RecentConnectionError[];
  };
  route_failures: RouteFailureDiagnostic[];
}

interface AgentBase extends AgentTransportPolicy {
  id: number;
  agent_id: string;
  name: string;
  status: number;
  tags: string;
  proxy_url: string;
  relay_mode: RelayMode;
  last_seen: number;
  created_at: number;
}

export interface AgentRecord extends AgentBase {
  secret?: string;
  http_addresses: string;
  relay_uri: string;
}

export interface AgentListItem extends AgentBase {
  // Legacy admin-only field; when present it contains effective addresses.
  http_addresses?: string;
  configured_http_addresses?: string;
  effective_http_addresses?: string;
  connection: ConnectionSummary;
}

export type Agent = AgentListItem;

export type AgentPatch = Partial<
  Pick<
    AgentRecord,
    | "name"
    | "status"
    | "tags"
    | "http_addresses"
    | "proxy_url"
    | "relay_mode"
    | "relay_uri"
    | "direct_inbound_enabled"
    | "direct_outbound_enabled"
    | "relay_inbound_enabled"
    | "relay_outbound_enabled"
  >
>;

export interface OnlineAgentInfo {
  agent_id: string;
  name: string;
  tags: string;
  http_addresses: string;
  configured_http_addresses?: string;
  effective_http_addresses?: string;
  last_seen: number;
  pending_usage?: number;
}

export interface CacheEntityStats {
  hits: number;
  misses: number;
  evictions: number;
  negative_hits: number;
  size: number;
  capacity: number;
  load_errors: number;
  invalidations: number;
  kind?: "lru" | "index";
  extra?: Record<string, number>;
}

export interface AgentRuntime {
  uptime: number;
  cached_tokens: number;
  cached_channels: number;
  cached_models: number;
  active_connections: number;
  version: number;
  master_version: number;
  pending_usage: number;
  cache_stats?: Record<string, CacheEntityStats>;
}

export type AgentDetail = AgentRecord & {
  configured_http_addresses?: string;
  effective_http_addresses?: string;
  runtime: AgentRuntime | null;
  connection: ConnectionSnapshot;
  route_targets: RouteTargetsPage;
};

export interface UsageLog {
  id: number;
  user_id: number;
  token_id: number;
  channel_id: number;
  private_channel_id: number;
  owner_type: "admin" | "private";
  channel_name: string;
  agent_id: string;
  model_name: string;
  prompt_tokens: number;
  completion_tokens: number;
  input_cost: number;
  output_cost: number;
  total_cost: number;
  cache_read_cost?: number;
  cache_write_cost?: number;
  raw_input_cost?: number | null;
  raw_output_cost?: number | null;
  raw_cache_read_cost?: number | null;
  raw_cache_write_cost?: number | null;
  billing_factor?: number | null;
  free?: boolean;
  price_ratio?: number;
  is_stream: boolean;
  duration: number;
  request_id: string;
  client_ip: string;
  token_name: string;
  upstream_model: string;
  first_response_ms: number;
  cache_read_tokens: number;
  cache_write_tokens: number;
  affinity_status?: string;
  affinity_recorded?: boolean;
  inbound_protocol: string;
  outbound_protocol: string;
  use_legacy: boolean;
  status: number;
  error_message: string;
  other: string;
  has_trace: boolean;
  trace_retention_status?: TraceRetentionStatus;
  created_at: number;
  fallback_chain?: Array<{
    seq: number;
    channel_id: number;
    channel_name: string;
    source: string;
    real_model: string;
    retries: number;
    by_affinity?: boolean;
    breaker_open?: boolean;
    http_status?: number;
    status: string;
    error_type?: string;
    error_message?: string;
    duration_ms: number;
    has_trace?: boolean;
  }>;
  rate_limit_decision?: string;
  rate_limit_wait_ms?: number;
  rate_limit_reason?: string;
  rate_limit_hits?: RateLimitHit[];
}

export type TraceRetentionStatus =
  | "full"
  | "headers_only"
  | "body_truncated"
  | "body_trimmed"
  | "trace_stripped"
  | "billing_only"
  | "disabled";

/** 一条限流规则在某次请求里的命中明细，对应后端 models.RateLimitHit。 */
export interface RateLimitHit {
  limiter_id: number;
  name: string;
  /** metric/key_by，如 "concurrency/per_channel" */
  dimension: string;
  /** 命中的分桶键（后端 bucketOf），如 "c:channel:42"/"u:123"，排障定位到具体桶 */
  bucket?: string;
  /** allow | queued | rejected */
  decision: string;
  wait_ms: number;
}

export interface UsageLogTrace {
  id: number;
  request_id: string;
  attempt_index: number;
  inbound_path: string;
  outbound_path: string;
  inbound_headers: string;
  outbound_headers: string;
  inbound_body: string;
  outbound_body: string;
  response_headers: string;
  response_body: string;
  client_response_body: string;
  upstream_status: number;
  created_at: number;
}

export interface BillingOverviewResponse {
  total_cost: number;
  request_count: number;
  success_rate: number;
  active_tokens: number;
  total_tokens: number;
}

export interface BillingTokenRow {
  user_id: number;
  token_id: number;
  token_name: string;
  request_count: number;
  success_count: number;
  failed_count: number;
  prompt_tokens: number;
  completion_tokens: number;
  cache_read_tokens: number;
  cache_write_tokens: number;
  input_cost: number;
  output_cost: number;
  total_cost: number;
  last_used_at: number;
  spark_24h?: number[];
}

export interface BillingTokenDailyRow {
  date: string;
  request_count: number;
  success_count: number;
  failed_count: number;
  prompt_tokens: number;
  completion_tokens: number;
  cache_read_tokens: number;
  cache_write_tokens: number;
  input_cost: number;
  output_cost: number;
  total_cost: number;
  last_used_at: number;
}

export interface BillingChannelRow {
  channel_id: number;
  channel_name: string;
  channel_type: number;
  request_count: number;
  success_count: number;
  failed_count: number;
  prompt_tokens: number;
  completion_tokens: number;
  cache_read_tokens: number;
  cache_write_tokens: number;
  input_cost: number;
  output_cost: number;
  total_cost: number;
  last_used_at: number;
  spark_24h?: number[];
}

export interface BillingChannelDailyRow {
  date: string;
  request_count: number;
  success_count: number;
  failed_count: number;
  prompt_tokens: number;
  completion_tokens: number;
  cache_read_tokens: number;
  cache_write_tokens: number;
  input_cost: number;
  output_cost: number;
  total_cost: number;
  last_used_at: number;
}

export interface BillingDailyResponse<T> {
  items: T[];
}

export interface BillingOverviewQueryParams {
  start_date?: string;
  end_date?: string;
  user_id?: number;
  token_id?: number;
}

export interface BillingTokenQueryParams {
  page?: number;
  page_size?: number;
  start_date?: string;
  end_date?: string;
  token_id?: number;
  user_id?: number;
  search?: string;
  min_tokens?: number;
}

export interface BillingTokenDailyQueryParams {
  start_date?: string;
  end_date?: string;
  user_id?: number;
}

export interface BillingChannelQueryParams {
  page?: number;
  page_size?: number;
  start_date?: string;
  end_date?: string;
  channel_id?: number;
  search?: string;
  channel_type?: number;
  min_tokens?: number;
}

/** 单渠道按 model_name 分组的用量/计费细分行。total_cost=billed(折后实付), raw_cost=raw(折前原价)。 */
export interface ChannelModelBreakdownRow {
  model_name: string;
  requests: number;
  prompt_tokens: number;
  completion_tokens: number;
  cache_read_tokens: number;
  cache_write_tokens: number;
  total_cost: number;
  raw_cost: number;
}

export interface ChannelModelBreakdownResponse {
  rows: ChannelModelBreakdownRow[];
}

export interface BillingChannelDailyQueryParams {
  start_date?: string;
  end_date?: string;
}

export interface BillingRebuildRequest {
  start_date?: string;
  end_date?: string;
  targets?: string[];
}

export interface BillingRebuildSubmitResponse {
  job_id: string;
  total_slices: number;
}

export type RebuildJobStatus = "running" | "succeeded" | "failed" | "canceled";

export interface RebuildJob {
  id: string;
  status: RebuildJobStatus;
  done_slices: number;
  total_slices: number;
  replayed_logs: number;
  started_at: number;
  finished_at?: number;
  error?: string;
}

export interface RebuildJobListResponse {
  jobs: RebuildJob[];
}

export interface ChannelTestResponse {
  success: boolean;
  status_code?: number;
  response?: string;
  error?: string;
  time_cost: number;
  model?: string;
}

export interface ChannelTestParams {
  id: number;
  model?: string;
  endpoint_type?: string;
  stream?: boolean;
  agent_id?: string;
}

export interface PaginatedResponse<T> {
  data: T[];
  total: number;
  page: number;
  page_size: number;
}

export interface PaginatedParams {
  page?: number;
  page_size?: number;
  search?: string;
  [key: string]: string | number | undefined;
}

export interface Stats {
  // Admin fields (optional for normal users)
  users?: number;
  channels?: number;
  models?: number;
  agents?: number;
  connected_agents?: number;
  // Common fields
  tokens: number;
  usage_logs: number;
  total_cost: number;
  // User fields (optional for admin)
  quota?: number;
  used_quota?: number;
}

export interface TrendItem {
  date: string;
  requests: number;
  prompt_tokens: number;
  completion_tokens: number;
  cost: number;
}

export interface TokenTemplate {
  id: number;
  name: string;
  models: string;
  expiry_days: number;
  status: number;
  created_at: number;
  updated_at: number;
  allowed_channel_ids?: number[];
  allowed_group_ids?: number[];
  byok_only?: boolean;
}

export interface UserGroup {
  id: number;
  name: string;
  description: string;
  status: number;
  allowed_channel_ids?: number[];
  models: string;
  created_at: number;
  updated_at: number;
  user_count?: number;
  byok_enabled?: boolean | null;
  byok_max_channels?: number | null;
}

export interface AuthPayload {
  user_id: number;
  username: string;
  display_name?: string;
  avatar_url?: string;
  role: number;
  exp: number;
}

export interface TableStats {
  database: "core" | "log";
  name: string;
  count: number;
}

export interface SystemInfo {
  version: string;
  go_version: string;
  start_time: number;
  uptime_sec: number;
  memory_alloc: number;
  memory_sys: number;
  num_gc: number;
  num_goroutine: number;
  online_agents: number;
}

export interface SystemStatsResponse {
  tables: TableStats[];
  system: SystemInfo;
  storage: StorageStatus;
}

export interface DatabaseStatus {
  status: "available" | "unavailable";
  path: string;
  schema_version: string;
  last_error: string;
  size_bytes: number;
  open_connections: number;
}

export interface LogDeliveryQueueStatus {
  pending: number;
  retry: number;
  inflight: number;
  bytes: number;
  oldest_seconds: number;
  dropped: number;
  last_error: string;
}

export interface StorageStatus {
  core_db: DatabaseStatus;
  log_db: DatabaseStatus;
  legacy_db: DatabaseStatus;
  legacy_artifact: LegacyArtifactStatus;
  log_delivery_queue: LogDeliveryQueueStatus;
  history_backfill: HistoryBackfillStatus;
}

export interface LegacyArtifactStatus {
  available: boolean;
  last_error: string;
  path: string;
  size_bytes: number;
  exists: boolean;
  in_use: boolean;
  can_delete: boolean;
  delete_error: string;
}

export interface HistoryCursorStatus {
  last_source_id: number;
  processed_rows: number;
  skipped: boolean;
}

export interface HistoryBackfillStatus {
  state: "" | "pending" | "copying" | "caught_up" | "degraded" | "completed" | "source_deleted";
  source_kind: "" | "monolith" | "v5_core" | "none";
  source_path: string;
  source_size_bytes: number;
  billing: HistoryCursorStatus;
  requests: HistoryCursorStatus;
  traces: HistoryCursorStatus;
  rows_per_second: number;
  last_error: string;
  last_successful_at_unix: number;
  can_complete: boolean;
  can_delete_source: boolean;
}

export interface RetryLogQueueResponse {
  woken: boolean;
}

export interface ClearLogBacklogResponse {
  pending: number;
  retry: number;
  dropped: number;
  bytes: number;
}

export interface RetryHistoryBackfillResponse {
  woken: boolean;
}

export interface SkipHistoryBackfillResponse {
  skipped: boolean;
}

export interface CompleteHistoryBackfillResponse {
  completed: boolean;
}

export interface DeleteLegacyFileResponse {
  deleted: boolean;
}

export type CleanupDatabase = "core" | "log";
export type CleanupTableName =
  | "request_logs"
  | "request_traces"
  | "usage_hourly_buckets"
  | "usage_duration_histograms"
  | "usage_ttft_histograms"
  | "usage_tps_histograms"
  | "usage_user_ttft_histograms"
  | "usage_user_tps_histograms"
  | "billing_logs"
  | "token_daily_billings"
  | "channel_daily_billings";

export interface CleanupTableRef {
  database: CleanupDatabase;
  table: CleanupTableName;
}

export interface CleanupTablePreview extends CleanupTableRef {
  cutoff_date: string;
  total: number;
  to_delete: number;
  snapshot_max_key: string;
}

export interface CleanupBatchRequest extends CleanupTableRef {
  cutoff_date: string;
  snapshot_max_key: string;
}

export interface CleanupBatchResponse {
  deleted: number;
  has_more: boolean;
}

export interface AgentRoute {
  id: number;
  source_type: string;
  source_id: number;
  model: string;
  agent_id: string;
  agent_tag: string;
  priority: number;
  created_at: number;
  updated_at: number;
}

export interface AgentRouteOverviewItem extends AgentRoute {
  source_name: string;
  agent_name: string;
}

export interface ClusterEntityStats {
  hits: number;
  misses: number;
  evictions: number;
  negative_hits: number;
  size: number;
  capacity: number;
  hit_rate: number | null;
  util: number | null;
  load_errors: number;
  invalidations: number;
  kind?: "lru" | "index";
  extra?: Record<string, number>;
}

export interface AgentCacheSnapshot {
  agent_id: string;
  name: string;
  online: boolean;
  last_seen: number;
  cache_stats?: Record<string, CacheEntityStats>;
}

export interface CacheStatsResponse {
  agents: AgentCacheSnapshot[];
  cluster: Record<string, ClusterEntityStats>;
}

export interface RoutingMember {
  ref: string;
  kind?: "" | "model" | "routing";
  priority: number;
  weight: number;
}

export interface ModelRouting {
  id: number;
  name: string;
  scope: 'global' | 'user' | 'token';
  user_id: number;
  token_id: number;
  members: RoutingMember[] | string;
  enabled: boolean;
  remark: string;
  created_at: number;
  updated_at: number;
}

export interface RoutingCandidates {
  models: string[];
  global_routings: string[];
  visible_refs?: string[];
}

export interface RoutingNamesResp {
  names: string[];
}

export interface RoutingPreviewNode {
  ref: string;
  kind: 'model' | 'routing' | 'invalid';
  scope?: 'global' | 'user';
  priority: number;
  weight: number;
  effective_pct: number;
  children?: RoutingPreviewNode[];
  error?: 'not_found' | 'disabled' | 'cycle' | 'max_depth';
}

export interface RoutingPreview {
  root: RoutingPreviewNode;
  effective_weights: Array<{ ref: string; percent: number }>;
  warnings: string[];
}

export interface SyncPreviewItem {
  token_id: number;
  token_name: string;
  models_before: string;
  models_after: string;
  channels_before: number[];
  channels_after: number[];
  byok_only_before?: boolean;
  byok_only_after?: boolean;
}

export interface SyncPreviewResponse {
  template_id: number;
  template_name: string;
  total: number;
  changed: number;
  unchanged: number;
  items: SyncPreviewItem[];
}

export interface TokenTemplateSyncResponse {
  template_id: number;
  synced: number;
  skipped_unchanged: number;
}

export interface ScriptScope {
  channel_ids?: number[];
  private_channel_ids?: number[];
  model_names?: string[];
  group_ids?: number[];
  user_ids?: number[];
}

export interface AdminScript {
  id: number;
  name: string;
  code: string;
  enabled: boolean;
  priority: number;
  scope: ScriptScope;
  created_at: number;
  updated_at: number;
}

export interface InviteCodeRow {
  id: number;
  code: string;
  creator_id: number;
  max_uses: number;
  used_count: number;
  expires_at: number;
  note: string;
  created_at: number;
  updated_at: number;
}

export interface ChannelDataFlowStep {
  key: string;
  title: string;
  config_ref: string;
  active: boolean;
  detail?: string;
}

export interface ChannelDataFlowResponse {
  channel_id: number;
  resolved_protocol: string;
  steps: ChannelDataFlowStep[];
}

export type LimiterMetric = "concurrency" | "rate";
export type LimiterKeyBy =
  | "shared"
  | "per_user"
  | "per_group"
  | "per_channel"
  | "per_channel_user";
export type LimiterChannelScope = "admin" | "private" | "all" | "";
export type LimiterAction = "reject" | "wait";
export type LimiterTargetType =
  | "global"
  | "channel"
  | "user_group"
  | "user"
  | "api_service"
  | "api_route"
  | "api_upstream";

export interface RequestLimiter {
  id: number;
  name: string;
  enabled: boolean;
  metric: LimiterMetric;
  capacity: number;
  window_ms: number;
  key_by: LimiterKeyBy;
  channel_scope: LimiterChannelScope;
  action: LimiterAction;
  queue_size: number;
  queue_time_ms: number;
  priority: number;
  created_at: number;
  updated_at: number;
}

export interface LimiterBinding {
  id: number;
  limiter_id: number;
  target_type: LimiterTargetType;
  target_id: number;
  enabled: boolean;
  created_at: number;
}

export interface UsageView {
  route_source_agent_id?: string;
  user_id: number;
  token_name?: string;
  channel_id: number;
  private_channel_id?: number;
  owner_type?: string;
  model_name: string;
  upstream_model?: string;
  inbound_protocol?: string;
  outbound_protocol?: string;
  is_stream: boolean;
  status?: number;
  rate_limit_decision?: string;
  rate_limit_wait_ms?: number;
  rate_limit_reason?: string;
  // 以下字段已在 master→浏览器的 inflight 响应里（Snapshot.View 即完整 UsageLogEntry），
  // 此前只是没在前端类型里声明。mid-flight 为部分值，故全部可选。
  prompt_tokens?: number;
  completion_tokens?: number;
  cache_read_tokens?: number;
  cache_write_tokens?: number;
  first_response_ms?: number;
  client_ip?: string;
  duration?: number;
  routing_name?: string;
  fallback_chain?: UsageLog["fallback_chain"];
  rate_limit_hits?: RateLimitHit[];
}

export interface AttemptInProgress {
  seq: number;
  channel_id: number;
  channel_name: string;
  source: string;
  real_model: string;
}

export interface InflightProgress {
  upstream_body_bytes: number | null;
  client_body_bytes: number | null;
  upstream_idle_ms: number | null;
  client_idle_ms: number | null;
}

export interface FailedAgent {
  agent_id: number;
  agent_name: string;
  error: string;
  code?: string;
  elapsed_ms?: number;
}

export interface InflightSnapshot {
  id: number;
  req_id: string;
  view: UsageView;
  stage: string;
  elapsed_ms: number;
  queued_ms: number;
  queued_reason: string;
  current_attempt?: AttemptInProgress;
  progress?: InflightProgress;
  attempt_progress?: InflightProgress;
}
export interface GlobalInflightRow extends InflightSnapshot {
  agent_id: number;
  agent_name: string;
}
export interface AllInflightResponse {
  requests: GlobalInflightRow[];
  failed_agents: FailedAgent[];
  successful_agent_ids: number[];
}
export interface LimiterBucketRow {
  limiter_id: number;
  name: string;
  bucket: string;
  metric: string;
  key_by: string;
  occupied: number;
  capacity: number;
  waiters: number;
  window_end_ms: number;
  per_agent: { agent_id: number; agent_name: string; occupied: number; capacity: number; waiters: number }[];
}
export interface LimiterUsageResponse {
  buckets: LimiterBucketRow[];
  failed_agents: FailedAgent[];
  successful_agent_ids: number[];
}
export interface AgentBreakerCell {
  agent_id: number;
  agent_name: string;
  state: string; // "closed" | "open" | "half-open"
  remaining_ms: number;
  failures: number;
  successes: number;
  failure_rate: number;
}
export interface ChannelBreakerRow {
  source: string;
  channel_id: number;
  worst_state: string;
  open_agents: number;
  total_agents: number;
  agents: AgentBreakerCell[];
}
export interface BreakerBoardResponse {
  channels: ChannelBreakerRow[];
  failed_agents: FailedAgent[];
  successful_agent_ids: number[];
}
export interface AgentHealthRow {
  agent_id: string;
  requests: number;
  failed: number;
  error_rate: number;
  qps: number;
  window_secs: number;
}
export interface RecentHealthResponse {
  agents: AgentHealthRow[];
  window_secs: number;
}
export interface DeliveryQueueItem {
  request_id: string;
  queue_id?: string;
  usage_type?: "llm" | "api";
  bytes: number;
  attempts: number;
  degrade_level: number;
  next_at: number;
}
export interface AgentQueueRow {
  agent_id: number;
  agent_name: string;
  store_len: number;
  retry_len: number;
  total_bytes: number;
  oldest_ts: number;
  last_success_at: number;
  last_error: string;
  inflight: number;
  shared_usage_dropped: number;
  api_trace_slimmed: number;
  items: DeliveryQueueItem[];
}
export interface LogBacklog {
  pending: number;
  retry: number;
  inflight: number;
  bytes: number;
  oldest_seconds: number;
  dropped: number;
  last_error: string;
  schema_ready: boolean;
}
export interface DeliveryBoardResponse {
  agents: AgentQueueRow[];
  failed_agents: FailedAgent[];
  successful_agent_ids: number[];
  log_backlog: LogBacklog;
}
export interface DeliveryOpRequest {
  agent_id: number;
  op: "retry_now" | "degrade" | "drop";
  queue_ids?: string[];
  request_ids?: string[];
  level?: number;
}
export interface DeliveryOpResponse {
  affected: number;
}
