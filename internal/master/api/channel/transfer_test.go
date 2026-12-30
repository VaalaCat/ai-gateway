package channel

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/VaalaCat/ai-gateway/internal/billing"
	"github.com/VaalaCat/ai-gateway/internal/master/api"
	"github.com/VaalaCat/ai-gateway/internal/master/channelfile"
	"github.com/VaalaCat/ai-gateway/internal/models"
	"github.com/VaalaCat/ai-gateway/internal/pkg/app"
	"github.com/VaalaCat/ai-gateway/internal/pkg/eventbus"
	"github.com/VaalaCat/ai-gateway/internal/pkg/events"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
)

func TestChannelQuotaFormAndTransfer(t *testing.T) {
	db := setupTestDB(t)
	ctx, _ := newBatchEditTestContext(t, db, nil)
	h := &Handler{}
	period := billing.Period{Kind: billing.PeriodDaily}
	created, err := h.Create(ctx, CreateRequest{Name: "quota-source", DisableAt: 1893456000, Quotas: []billing.QuotaSpec{{Metric: billing.MetricCalls, Limit: 20, Period: period}}})
	require.NoError(t, err)
	var rules []models.Quota
	require.NoError(t, db.Find(&rules).Error)
	require.Len(t, rules, 1)
	id, quotaID := rules[0].OwnerID, rules[0].ID
	require.Equal(t, created.Value.ID, id)
	used := models.QuotaUsage{QuotaID: quotaID, Metric: billing.MetricCalls, PeriodStart: period.StartAt(time.Now()), Used: 9}
	require.NoError(t, db.Create(&used).Error)
	requestID := fmt.Sprint(id)
	updated, err := h.Update(ctx, UpdateRequest{ID: requestID, Fields: map[string]any{
		"status": float64(0), "quotas": []billing.QuotaSpec{{Metric: billing.MetricCalls, Limit: 30, Period: period}},
	}})
	require.NoError(t, err)
	require.EqualValues(t, 1893456000, updated.DisableAt)
	require.EqualValues(t, 30, updated.Quotas[0].Limit)
	_, err = h.BatchEdit(ctx, BatchEditRequest{IDs: []int64{int64(id)}, Fields: map[string]any{
		"disable_at": float64(0), "quotas": []billing.QuotaSpec{{Metric: billing.MetricCalls, Limit: 40, Period: period}},
	}})
	require.NoError(t, err)
	got, err := h.Get(ctx, api.IDPathRequest{ID: requestID})
	require.NoError(t, err)
	require.Equal(t, uint(id), got.ID)
	require.Zero(t, got.DisableAt)
	require.Zero(t, got.Status)
	require.EqualValues(t, 40, got.Quotas[0].Limit)
	require.NoError(t, db.Find(&rules).Error)
	require.Len(t, rules, 1)
	require.Equal(t, quotaID, rules[0].ID)
	var usages []models.QuotaUsage
	require.NoError(t, db.Find(&usages).Error)
	require.Equal(t, []models.QuotaUsage{used}, usages)

	envelope, err := exportAdminChannels(ctx, channelfile.Selection[ExportFilter]{Mode: "ids", IDs: []uint{id}})
	require.NoError(t, err)
	var body bytes.Buffer
	require.NoError(t, channelfile.Encode(&body, envelope))
	for _, field := range []string{`"owner_id"`, `"quota_id"`, `"period_start"`, `"used"`, `"limit_state"`} {
		require.NotContains(t, body.String(), field)
	}
	status, response := runAdminChannelImport(t, db, false, body.String())
	require.Equal(t, http.StatusCreated, status, string(response))
	require.NoError(t, db.Order("id").Find(&rules).Error)
	require.Len(t, rules, 2)
	require.NotEqual(t, id, rules[1].OwnerID)
	require.NotEqual(t, quotaID, rules[1].ID)
	require.EqualValues(t, 40, rules[1].Limit)
	require.NoError(t, db.Find(&usages).Error)
	require.Equal(t, []models.QuotaUsage{used}, usages)
	_, err = h.Update(ctx, UpdateRequest{ID: requestID, Fields: map[string]any{"quotas": []any{}}})
	require.NoError(t, err)
	got, err = h.Get(ctx, api.IDPathRequest{ID: requestID})
	require.NoError(t, err)
	require.Empty(t, got.Quotas)
}

func TestAdminChannelTransferMapping(t *testing.T) {
	t.Run("success exports plaintext and typed fields", func(t *testing.T) {
		row := models.Channel{
			ChannelCore: models.ChannelCore{Name: "main", Status: 0, Type: 1, Weight: 2},
			Key:         "secret", Models: "a,b", ModelMapping: `{"a":"upstream"}`,
			PublicDisplayName: "OpenAI US",
		}
		file, err := adminChannelToFile(row)
		if err != nil {
			t.Fatal(err)
		}
		if file.Key != "secret" || file.Status != 0 || len(file.Models) != 2 || file.ModelMapping["a"] != "upstream" || file.PublicDisplayName != "OpenAI US" {
			t.Fatalf("unexpected file: %#v", file)
		}
		input := adminFileToCreateInput(file, file.Name)
		channel, err := buildAdminChannel(input)
		if err != nil {
			t.Fatal(err)
		}
		if channel.PublicDisplayName != "OpenAI US" {
			t.Fatalf("round-trip public display name = %q, want %q", channel.PublicDisplayName, "OpenAI US")
		}

		db := setupTestDB(t)
		body, err := json.Marshal(channelfile.NewEnvelope(
			channelfile.KindAdminChannels,
			time.Date(2026, time.July, 31, 0, 0, 0, 0, time.UTC),
			[]channelfile.AdminChannel{file},
		))
		if err != nil {
			t.Fatal(err)
		}
		status, response := runAdminChannelImport(t, db, false, string(body))
		if status != http.StatusCreated {
			t.Fatalf("status = %d, body = %s", status, response)
		}
		var imported models.Channel
		if err := db.Where("name = ?", "main").First(&imported).Error; err != nil {
			t.Fatal(err)
		}
		if imported.PublicDisplayName != "OpenAI US" {
			t.Fatalf("imported public display name = %q, want %q", imported.PublicDisplayName, "OpenAI US")
		}
	})

	t.Run("failure rejects corrupt stored mapping", func(t *testing.T) {
		_, err := adminChannelToFile(models.Channel{ModelMapping: "{"})
		if err == nil {
			t.Fatal("corrupt mapping exported")
		}
	})

	t.Run("boundary preserves disabled status and zero overrides", func(t *testing.T) {
		file := channelfile.AdminChannel{Name: "off", Status: 0, PriceRatio: 0, PublicDisplayName: "OpenAI US"}
		input := adminFileToCreateInput(file, "off-2")
		if input.Name != "off-2" || input.Status != 0 || input.PriceRatio != 0 || input.PublicDisplayName != "OpenAI US" {
			t.Fatalf("unexpected input: %#v", input)
		}
	})
}

func TestAdminChannelImportHTTP(t *testing.T) {
	t.Run("dry-run accepts BYOK file as admin target", func(t *testing.T) {
		db := setupTestDB(t)
		body := `{"schema_version":1,"kind":"byok_channels","exported_at":"2026-07-16T00:00:00Z","channels":[{"name":"from-byok","status":1,"type":1,"key":"secret","base_url":"https://api.openai.com","models":["gpt-4o"],"model_mapping":{"gpt-4o":"upstream"},"weight":2,"affinity":{}}]}`
		status, response := runAdminChannelImport(t, db, true, body)
		if status != http.StatusOK {
			t.Fatalf("status = %d, body = %s", status, response)
		}
		var preview channelfile.Preview
		if err := json.Unmarshal(response, &preview); err != nil {
			t.Fatal(err)
		}
		if preview.Kind != channelfile.KindAdminChannels || preview.Ready != 1 || preview.Failed != 0 {
			t.Fatalf("unexpected preview: %#v", preview)
		}
		var count int64
		if err := db.Model(&models.Channel{}).Count(&count).Error; err != nil || count != 0 {
			t.Fatalf("dry-run created %d channels: %v", count, err)
		}
	})

	t.Run("rejects unknown BYOK source field before creation", func(t *testing.T) {
		db := setupTestDB(t)
		body := `{"schema_version":1,"kind":"byok_channels","exported_at":"2026-07-16T00:00:00Z","channels":[{"name":"bad","proxy_url":"http://not-valid-for-byok"}]}`
		status, _ := runAdminChannelImport(t, db, true, body)
		if status != http.StatusBadRequest {
			t.Fatalf("status = %d, want 400", status)
		}
		var count int64
		if err := db.Model(&models.Channel{}).Count(&count).Error; err != nil || count != 0 {
			t.Fatalf("invalid file created %d channels: %v", count, err)
		}
	})

	t.Run("native admin file keeps target kind", func(t *testing.T) {
		db := setupTestDB(t)
		body := `{"schema_version":1,"kind":"admin_channels","exported_at":"2026-07-16T00:00:00Z","channels":[]}`
		status, response := runAdminChannelImport(t, db, true, body)
		if status != http.StatusOK {
			t.Fatalf("status = %d, body = %s", status, response)
		}
		var preview channelfile.Preview
		if err := json.Unmarshal(response, &preview); err != nil {
			t.Fatal(err)
		}
		if preview.Kind != channelfile.KindAdminChannels || preview.Total != 0 {
			t.Fatalf("unexpected preview: %#v", preview)
		}
	})

	t.Run("legacy admin file without public display name imports with empty value", func(t *testing.T) {
		db := setupTestDB(t)
		body := `{"schema_version":1,"kind":"admin_channels","exported_at":"2026-07-16T00:00:00Z","channels":[{"name":"legacy","status":1,"type":1,"key":"secret","models":[],"model_mapping":{},"affinity":{}}]}`
		status, response := runAdminChannelImport(t, db, false, body)
		if status != http.StatusCreated {
			t.Fatalf("status = %d, body = %s", status, response)
		}
		var channel models.Channel
		if err := db.Where("name = ?", "legacy").First(&channel).Error; err != nil {
			t.Fatal(err)
		}
		if channel.PublicDisplayName != "" {
			t.Fatalf("legacy public display name = %q, want empty", channel.PublicDisplayName)
		}
	})

	t.Run("rejects non-binary auto ban without creating rows", func(t *testing.T) {
		for name, value := range map[string]string{"positive": "2", "negative": "-1", "fractional": "0.5", "string": `"1"`} {
			t.Run(name, func(t *testing.T) {
				db := setupTestDB(t)
				bus := eventbus.NewMemoryBus()
				published := make([]uint, 0)
				_, err := events.Subscribe(bus, events.ChannelCreateTopic, func(_ context.Context, channel models.Channel) error {
					published = append(published, channel.ID)
					return nil
				})
				require.NoError(t, err)
				body := fmt.Sprintf(`{"schema_version":1,"kind":"admin_channels","exported_at":"2026-07-16T00:00:00Z","channels":[{"name":"bad-auto-ban","status":1,"auto_ban":%s,"price_ratio":1,"affinity":{}}]}`, value)
				status, _ := runAdminChannelImportWithBus(t, db, bus, false, body)
				if status != http.StatusBadRequest {
					t.Fatalf("status = %d, want 400", status)
				}
				var count int64
				require.NoError(t, db.Model(&models.Channel{}).Count(&count).Error)
				require.Zero(t, count)
				require.Empty(t, published)
			})
		}
	})
}

func runAdminChannelImport(t *testing.T, db *gorm.DB, dryRun bool, body string) (int, []byte) {
	t.Helper()
	return runAdminChannelImportWithBus(t, db, eventbus.NewMemoryBus(), dryRun, body)
}

func runAdminChannelImportWithBus(t *testing.T, db *gorm.DB, bus app.EventBus, dryRun bool, body string) (int, []byte) {
	t.Helper()
	application := app.NewApplication()
	application.SetCoreDB(db)
	application.SetEventBus(bus)
	adapter := api.NewAdapter(nil, nil, application)

	path := "/api/admin/channels/import"
	if dryRun {
		path += "?dry_run=true"
	}
	recorder := httptest.NewRecorder()
	ginCtx, _ := gin.CreateTestContext(recorder)
	ginCtx.Request = httptest.NewRequest(http.MethodPost, path, strings.NewReader(body))
	(&Handler{}).ImportHTTP(adapter)(ginCtx)
	return recorder.Code, recorder.Body.Bytes()
}
