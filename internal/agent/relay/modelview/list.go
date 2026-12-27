// Package modelview 计算请求方可见的模型列表和路由成员候选。
// 该域不依赖 chat completion 的 state.RelayContext；只需要 caller 的 UserInfo
// 与一个最小数据接口 ModelStore（*cache.Store 天然满足）。
package modelview

import (
	"context"
	"github.com/VaalaCat/ai-gateway/internal/agent/relay/pipeline/plan"
	"github.com/VaalaCat/ai-gateway/internal/models"
	"github.com/VaalaCat/ai-gateway/internal/pkg/app"
	"github.com/VaalaCat/ai-gateway/internal/pkg/utils"
)

// ListedModel 是 modelview 给 handler 的 DTO。
// Created 时间戳由 handler 在转 OpenAI 响应时统一打，不进核心层（便于测试稳定）。
type ListedModel struct {
	Name    string
	OwnedBy string
}

const (
	OwnedByAdmin   = "ai-gateway"
	OwnedByBYOK    = "ai-gateway-byok"
	OwnedByRouting = "ai-gateway-routing"
)

// ModelStore 是 modelview 需要的最小数据访问接口。
// *cache.Store 天然满足；测试可注入 stub。
type ModelStore interface {
	GetAllModelNames() []string
	GetChannelsForModel(name string) []*models.Channel
	ListGlobalRoutingNames() []string
	ListUserRoutingNames(ctx context.Context, userID uint) []string
	ListTokenRoutingNames(ctx context.Context, tokenID uint) []string
	ListVisibleBYOKModelNamesForUser(userID uint) []string
}

// ListVisibleModels 返回 caller 在 /v1/models 中应见的模型列表。
//
// 顺序契约：
//  1. admin 段：来自 store.GetAllModelNames()，应用 4 层 AND 白名单，让位 routing
//  2. BYOK 段：来自 store.ListVisibleBYOKModelNamesForUser，应用 group/token model 白名单，让位 routing；不应用 channel 白名单
//  3. routing 段：global routing → user routing（去重保序）
//
// admin 与 BYOK 同名时合并去重，BYOK 覆盖 OwnedBy 为 OwnedByBYOK，保留 admin 段原位。
// BYOK 独有项追加在 admin 段末尾、routing 段之前。
//
// ui == nil 或 ui.UserID == 0 时按"未认证"语义处理：admin 段无白名单过滤、BYOK 段空、
// routing 段仅 global routing。
func ListVisibleModels(requestCtx context.Context, store ModelStore, ui *app.UserInfo) []ListedModel {
	ctx := newListingContext(requestCtx, store, ui, true)
	admin := collectAdmin(ctx)
	byok := collectBYOK(ctx)
	routing := collectRouting(ctx)
	return merge(admin, byok, routing)
}

// ListRoutingMemberCandidates 列出令牌可见的真实模型名和成员引用名。
func ListRoutingMemberCandidates(requestCtx context.Context, store ModelStore, ui *app.UserInfo) (modelNames, visibleRefs []string) {
	// 1. 分别收集真实模型和路由，保留同名的真实模型。
	ctx := newListingContext(requestCtx, store, ui, false)
	realModels := merge(collectAdmin(ctx), collectBYOK(ctx), nil)
	routings := collectRouting(ctx)

	// 2. 返回模型候选和去重后的可见引用。
	modelNames = make([]string, 0, len(realModels))
	visibleRefs = make([]string, 0, len(realModels)+len(routings))
	seen := make(map[string]bool, len(realModels))
	for _, model := range realModels {
		modelNames = append(modelNames, model.Name)
		visibleRefs = append(visibleRefs, model.Name)
		seen[model.Name] = true
	}
	for _, routing := range routings {
		if !seen[routing.Name] {
			visibleRefs = append(visibleRefs, routing.Name)
		}
	}
	return modelNames, visibleRefs
}

type listingContext struct {
	store ModelStore
	ui    *app.UserInfo
	// routingNames 是 global→user 顺序的有序、未去重切片，供 collectRouting 保序输出。
	// routingSet 只在 /v1/models 构建，真实模型与路由同名时隐藏真实模型。
	routingNames []string
	routingSet   map[string]struct{}
}

func newListingContext(ctx context.Context, store ModelStore, ui *app.UserInfo, hideShadowedModels bool) *listingContext {
	var names []string
	names = append(names, store.ListGlobalRoutingNames()...)
	if ui != nil && ui.UserID > 0 {
		names = append(names, store.ListUserRoutingNames(ctx, ui.UserID)...)
	}
	if ui != nil && ui.TokenID > 0 {
		names = append(names, store.ListTokenRoutingNames(ctx, ui.TokenID)...)
	}
	listing := &listingContext{store: store, ui: ui, routingNames: names}
	if hideShadowedModels {
		listing.routingSet = make(map[string]struct{}, len(names))
		for _, name := range names {
			listing.routingSet[name] = struct{}{}
		}
	}
	return listing
}

func collectAdmin(ctx *listingContext) []ListedModel {
	allModels := ctx.store.GetAllModelNames()
	var (
		tokenModels, groupModels                  []string
		allowedChannelIDs, groupAllowedChannelIDs []uint
	)
	if ctx.ui != nil {
		tokenModels = ctx.ui.TokenModels
		groupModels = ctx.ui.GroupModels
		allowedChannelIDs = ctx.ui.AllowedChannelIDs
		groupAllowedChannelIDs = ctx.ui.GroupAllowedChannelIDs
	}
	out := make([]ListedModel, 0, len(allModels))
	for _, name := range allModels {
		if _, isRouting := ctx.routingSet[name]; isRouting {
			continue
		}
		if len(groupAllowedChannelIDs) > 0 {
			if len(plan.FilterByAllowedChannels(ctx.store.GetChannelsForModel(name), groupAllowedChannelIDs)) == 0 {
				continue
			}
		}
		if len(allowedChannelIDs) > 0 {
			if len(plan.FilterByAllowedChannels(ctx.store.GetChannelsForModel(name), allowedChannelIDs)) == 0 {
				continue
			}
		}
		if len(groupModels) > 0 && !utils.ModelMatches(name, groupModels) {
			continue
		}
		if len(tokenModels) > 0 && !utils.ModelMatches(name, tokenModels) {
			continue
		}
		out = append(out, ListedModel{Name: name, OwnedBy: OwnedByAdmin})
	}
	return out
}

// collectBYOK 列出 caller 在 /v1/models 中应见的 BYOK 段模型。
//
// 过滤规则（与 spec §6.4 对齐）：
//  1. 未认证（ui == nil 或 ui.UserID == 0）→ 返回 nil
//  2. /v1/models 与 routing 段同名 → 跳过，让位 routing
//  3. GroupModels / TokenModels 非空时按 utils.ModelMatches 过滤
//  4. 不应用 channel 白名单（GroupAllowedChannelIDs / AllowedChannelIDs）—— BYOK
//     绕过 channel 白名单，与 chat completion pool.go 中 SourcePrivate 的行为一致。
func collectBYOK(ctx *listingContext) []ListedModel {
	if ctx.ui == nil || ctx.ui.UserID == 0 {
		return nil
	}
	names := ctx.store.ListVisibleBYOKModelNamesForUser(ctx.ui.UserID)
	if len(names) == 0 {
		return nil
	}
	tokenModels := ctx.ui.TokenModels
	groupModels := ctx.ui.GroupModels
	out := make([]ListedModel, 0, len(names))
	for _, name := range names {
		if _, isRouting := ctx.routingSet[name]; isRouting {
			continue
		}
		if len(groupModels) > 0 && !utils.ModelMatches(name, groupModels) {
			continue
		}
		if len(tokenModels) > 0 && !utils.ModelMatches(name, tokenModels) {
			continue
		}
		out = append(out, ListedModel{Name: name, OwnedBy: OwnedByBYOK})
	}
	return out
}

func collectRouting(ctx *listingContext) []ListedModel {
	out := make([]ListedModel, 0, len(ctx.routingNames))
	seen := make(map[string]struct{}, len(ctx.routingNames))
	for _, name := range ctx.routingNames {
		if _, dup := seen[name]; dup {
			continue
		}
		seen[name] = struct{}{}
		if ctx.ui != nil {
			if len(ctx.ui.GroupModels) > 0 && !utils.ModelMatches(name, ctx.ui.GroupModels) {
				continue
			}
			if len(ctx.ui.TokenModels) > 0 && !utils.ModelMatches(name, ctx.ui.TokenModels) {
				continue
			}
		}
		out = append(out, ListedModel{Name: name, OwnedBy: OwnedByRouting})
	}
	return out
}

func merge(admin, byok, routing []ListedModel) []ListedModel {
	result := make([]ListedModel, 0, len(admin)+len(byok)+len(routing))
	idx := make(map[string]int, len(admin)+len(byok))
	for _, m := range admin {
		idx[m.Name] = len(result)
		result = append(result, m)
	}
	for _, m := range byok {
		if i, dup := idx[m.Name]; dup {
			result[i].OwnedBy = OwnedByBYOK
			continue
		}
		idx[m.Name] = len(result)
		result = append(result, m)
	}
	result = append(result, routing...)
	return result
}
