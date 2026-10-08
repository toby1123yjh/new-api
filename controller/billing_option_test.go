package controller

import (
	"fmt"
	"math"
	"net/http"
	"net/http/httptest"
	"os"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/constant"
	"github.com/QuantumNous/new-api/model"
	"github.com/QuantumNous/new-api/pkg/billingexpr"
	"github.com/QuantumNous/new-api/pkg/jsplugin"
	"github.com/QuantumNous/new-api/relay"
	relaycommon "github.com/QuantumNous/new-api/relay/common"
	"github.com/QuantumNous/new-api/relay/helper"
	"github.com/QuantumNous/new-api/relaykit/dto"
	"github.com/QuantumNous/new-api/relaykit/types"
	"github.com/QuantumNous/new-api/service"
	"github.com/QuantumNous/new-api/setting/config"
	"github.com/QuantumNous/new-api/setting/operation_setting"
	"github.com/QuantumNous/new-api/setting/ratio_setting"
	"github.com/gin-gonic/gin"
	"github.com/glebarez/sqlite"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gorm.io/driver/mysql"
	"gorm.io/driver/postgres"
	"gorm.io/gorm"
	"gorm.io/gorm/schema"
)

// DSNs must identify disposable test databases. The log store uses a separate
// connection and table prefix to exercise a separately configured log database.
func TestModelMappingAccountingDatabaseMatrix(t *testing.T) {
	savedConfig := map[string]string{}
	require.NoError(t, config.GlobalConfig.SaveToDB(func(key, value string) error {
		savedConfig[key] = value
		return nil
	}))
	savedRatios, savedCompletion := ratio_setting.ModelRatio2JSONString(), ratio_setting.CompletionRatio2JSONString()
	savedGroups := ratio_setting.GroupRatio2JSONString()
	oldRedis, oldBatch, oldLog, oldExport := common.RedisEnabled, common.BatchUpdateEnabled, common.LogConsumeEnabled, common.DataExportEnabled
	oldQuotaPerUnit := common.QuotaPerUnit
	common.RedisEnabled, common.BatchUpdateEnabled, common.LogConsumeEnabled, common.DataExportEnabled = false, false, true, true
	operation_setting.GetQuotaSetting().PreConsumeMultiplier = 1
	common.QuotaPerUnit = 500000
	oldCache := model.CacheQuotaData
	model.CacheQuotaData = make(map[string]*model.QuotaData)
	t.Cleanup(func() {
		require.NoError(t, config.GlobalConfig.LoadFromDB(savedConfig))
		require.NoError(t, ratio_setting.UpdateModelRatioByJSONString(savedRatios))
		require.NoError(t, ratio_setting.UpdateCompletionRatioByJSONString(savedCompletion))
		require.NoError(t, ratio_setting.UpdateGroupRatioByJSONString(savedGroups))
		common.RedisEnabled, common.BatchUpdateEnabled, common.LogConsumeEnabled, common.DataExportEnabled = oldRedis, oldBatch, oldLog, oldExport
		common.QuotaPerUnit = oldQuotaPerUnit
		model.CacheQuotaData = oldCache
	})
	require.NoError(t, ratio_setting.UpdateModelRatioByJSONString(`{"mapping-alias":2,"mapping-base":4}`))
	require.NoError(t, ratio_setting.UpdateCompletionRatioByJSONString(`{"mapping-alias":1,"mapping-base":2}`))
	require.NoError(t, ratio_setting.UpdateGroupRatioByJSONString(`{"default":1}`))
	require.NoError(t, config.GlobalConfig.LoadFromDB(map[string]string{
		"billing_setting.billing_mode": `{"mapping-expression":"tiered_expr"}`,
		"billing_setting.billing_expr": `{"mapping-expression":"tier(\"base\", p * 10 + c * 20)"}`,
	}))
	for _, dialect := range []struct {
		name common.DatabaseType
		env  string
	}{
		{common.DatabaseTypeSQLite, ""},
		{common.DatabaseTypeMySQL, "TEST_MAPPING_MYSQL_DSN"},
		{common.DatabaseTypePostgreSQL, "TEST_MAPPING_POSTGRES_DSN"},
	} {
		t.Run(string(dialect.name), func(t *testing.T) {
			var driver gorm.Dialector = sqlite.Open(":memory:")
			if dialect.env != "" {
				dsn := os.Getenv(dialect.env)
				if dsn == "" {
					t.Skip(dialect.env + " is not configured")
				}
				if dialect.name == common.DatabaseTypeMySQL {
					driver = mysql.Open(dsn)
				} else {
					driver = postgres.New(postgres.Config{DSN: dsn, PreferSimpleProtocol: true})
				}
			}
			db, err := gorm.Open(driver, &gorm.Config{})
			require.NoError(t, err)
			logDB, err := gorm.Open(driver, &gorm.Config{NamingStrategy: schema.NamingStrategy{TablePrefix: "mapping_test_"}})
			require.NoError(t, err)
			for _, connection := range []*gorm.DB{db, logDB} {
				sqlDB, err := connection.DB()
				require.NoError(t, err)
				sqlDB.SetMaxOpenConns(1)
				t.Cleanup(func() { require.NoError(t, sqlDB.Close()) })
			}
			oldDB, oldLogDB := model.DB, model.LOG_DB
			oldMainType, oldLogType := common.MainDatabaseType(), common.LogDatabaseType()
			model.DB, model.LOG_DB = db, logDB
			common.SetDatabaseTypes(dialect.name, dialect.name)
			t.Cleanup(func() { model.DB, model.LOG_DB = oldDB, oldLogDB; common.SetDatabaseTypes(oldMainType, oldLogType) })
			require.NoError(t, db.AutoMigrate(&model.User{}, &model.Token{}, &model.Channel{}, &model.Task{}, &model.QuotaData{}))
			require.NoError(t, logDB.AutoMigrate(&model.Log{}))
			query := "select version()"
			if dialect.name == common.DatabaseTypeSQLite {
				query = "select sqlite_version()"
			}
			var version string
			require.NoError(t, db.Raw(query).Scan(&version).Error)
			t.Logf("database version: %s", version)
			for index, tc := range []struct {
				name, billingSource, statisticsSource, target, wantModel string
				wantCharge                                               int
			}{
				{"unchanged default", "", "", "mapping-base", "mapping-alias", 240},
				{"upstream price only", "upstream", "request", "mapping-base", "mapping-alias", 560},
				{"upstream statistics only", "request", "upstream", "mapping-base", "mapping-base", 240},
				{"both upstream", "upstream", "upstream", "mapping-base", "mapping-base", 560},
				{"upstream expression", "upstream", "request", "mapping-expression", "mapping-alias", 700},
			} {
				t.Run(tc.name, func(t *testing.T) {
					user := model.User{Username: fmt.Sprintf("mapping_case_%d", index), Quota: 2000000, Status: common.UserStatusEnabled}
					require.NoError(t, db.Create(&user).Error)
					token := model.Token{UserId: user.Id, Key: fmt.Sprintf("mapping-case-%d", index), RemainQuota: 2000000, Status: common.TokenStatusEnabled}
					require.NoError(t, db.Create(&token).Error)
					mapping, err := common.Marshal(map[string]string{"mapping-alias": "mapping-hop", "mapping-hop": tc.target})
					require.NoError(t, err)
					settings := dto.ChannelOtherSettings{ModelMappingPolicies: map[string]dto.ModelMappingPolicy{
						"mapping-alias": {BillingSource: tc.billingSource, StatisticsSource: tc.statisticsSource},
					}}
					settingsJSON, err := common.Marshal(settings)
					require.NoError(t, err)
					channel := model.Channel{Name: "mapping-test", Key: "unused", ModelMapping: common.GetPointer(string(mapping)), OtherSettings: string(settingsJSON)}
					require.NoError(t, channel.ValidateSettings())
					require.NoError(t, db.Create(&channel).Error)
					t.Cleanup(func() {
						model.SaveQuotaDataCache()
						require.NoError(t, logDB.Where("user_id = ?", user.Id).Delete(&model.Log{}).Error)
						require.NoError(t, db.Where("user_id = ?", user.Id).Delete(&model.QuotaData{}).Error)
						require.NoError(t, db.Where("user_id = ?", user.Id).Delete(&model.Task{}).Error)
						require.NoError(t, db.Unscoped().Delete(&token).Error)
						require.NoError(t, db.Unscoped().Delete(&user).Error)
						require.NoError(t, db.Delete(&channel).Error)
					})
					var reloaded model.Channel
					require.NoError(t, db.First(&reloaded, channel.Id).Error)
					assert.Equal(t, settings.ModelMappingPolicies, reloaded.GetOtherSettings().ModelMappingPolicies)
					ctx, _ := gin.CreateTestContext(httptest.NewRecorder())
					ctx.Request = httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil)
					ctx.Set("username", user.Username)
					ctx.Set("model_mapping", string(mapping))
					common.SetContextKey(ctx, constant.ContextKeyChannelOtherSetting, reloaded.GetOtherSettings())
					info := &relaycommon.RelayInfo{OriginModelName: "mapping-alias", UserId: user.Id, TokenId: token.Id, TokenKey: token.Key, UsingGroup: "default", UserGroup: "default", UserSetting: dto.UserSetting{BillingPreference: "wallet_only"}, ForcePreConsume: true, StartTime: time.Now(), FirstResponseTime: time.Now(), RelayFormat: types.RelayFormatOpenAI}
					price, err := helper.ModelPriceHelper(ctx, info, 100, &types.TokenCountMeta{MaxTokens: 20})
					require.NoError(t, err)
					assert.Nil(t, info.ChannelMeta, "pricing must not make the first attempt look like a retry")
					info.ChannelMeta = &relaycommon.ChannelMeta{ChannelId: channel.Id, UpstreamModelName: info.OriginModelName}
					require.NoError(t, helper.ModelMappedHelper(ctx, info, nil))
					assert.Equal(t, tc.target, info.UpstreamModelName)
					require.Nil(t, service.PreConsumeBilling(ctx, price.QuotaToPreConsume, info))
					service.PostTextConsumeQuota(ctx, info, &dto.Usage{PromptTokens: 100, CompletionTokens: 20, TotalTokens: 120}, nil)
					require.NoError(t, db.First(&user, user.Id).Error)
					require.NoError(t, db.First(&token, token.Id).Error)
					assert.Equal(t, 2000000-tc.wantCharge, user.Quota)
					assert.Equal(t, 2000000-tc.wantCharge, token.RemainQuota)
					var log model.Log
					require.NoError(t, logDB.Where("user_id = ?", user.Id).First(&log).Error)
					assert.Equal(t, tc.wantModel, log.ModelName)
					assert.Equal(t, tc.wantCharge, log.Quota)
					if info.MappingAccountingEnabled {
						var other map[string]any
						require.NoError(t, common.UnmarshalJsonStr(log.Other, &other))
						assert.Equal(t, "mapping-alias", other["request_model_name"])
						assert.Equal(t, info.GetBillingModelName(), other["billing_model_name"])
					}
					model.SaveQuotaDataCache()
					var usage model.QuotaData
					require.NoError(t, db.Where("user_id = ?", user.Id).First(&usage).Error)
					assert.Equal(t, tc.wantModel, usage.ModelName)
					assert.Equal(t, 120, usage.TokenUsed)
					assert.Equal(t, tc.wantCharge, usage.Quota)
					task := model.Task{UserId: user.Id, ChannelId: channel.Id, Group: "default", TaskID: fmt.Sprintf("mapping-task-%d", index), PrivateData: model.TaskPrivateData{TokenId: token.Id, BillingContext: &model.TaskBillingContext{OriginModelName: info.OriginModelName, BillingModelName: info.BillingModelName, StatisticsModelName: info.StatisticsModelName, TieredSnapshot: info.TieredBillingSnapshot}}}
					require.NoError(t, db.Create(&task).Error)
					var restored model.Task
					require.NoError(t, db.First(&restored, task.ID).Error)
					assert.Equal(t, task.PrivateData.BillingContext, restored.PrivateData.BillingContext)
					if tc.target == "mapping-expression" {
						_, err := helper.ModelPriceHelperPerCall(ctx, info)
						require.ErrorContains(t, err, "this per-call endpoint does not support")
					}
					// Later channel edits must not change the attribution frozen in a task.
					require.NoError(t, db.Model(&channel).Update("settings", "{}").Error)
					common.SetContextKey(ctx, constant.ContextKeyChannelOtherSetting, dto.ChannelOtherSettings{})
					wantTaskCharge := 90
					if tc.target == "mapping-expression" {
						service.RecalculateTaskQuota(ctx, &restored, wantTaskCharge, "usage settlement")
					} else {
						wantTaskCharge = 20
						if tc.billingSource == "upstream" {
							wantTaskCharge = 40
						}
						require.True(t, service.RecalculateTaskQuotaByTokens(ctx, &restored, 10))
					}
					assert.Equal(t, wantTaskCharge, restored.Quota)
					var adjustment model.Log
					require.NoError(t, logDB.Where("user_id = ? AND id > ?", user.Id, log.Id).First(&adjustment).Error)
					assert.Equal(t, tc.wantModel, adjustment.ModelName)
					assert.Equal(t, wantTaskCharge, adjustment.Quota)
					require.NoError(t, db.First(&user, user.Id).Error)
					require.NoError(t, db.First(&token, token.Id).Error)
					assert.Equal(t, 2000000-tc.wantCharge-wantTaskCharge, user.Quota)
					assert.Equal(t, user.Quota, token.RemainQuota)
					require.True(t, service.RefundTaskQuota(ctx, &restored, "task failed"))
					var refund model.Log
					require.NoError(t, logDB.Where("user_id = ? AND type = ?", user.Id, model.LogTypeRefund).First(&refund).Error)
					assert.Equal(t, tc.wantModel, refund.ModelName)
					assert.Equal(t, wantTaskCharge, refund.Quota)
					require.NoError(t, db.First(&user, user.Id).Error)
					require.NoError(t, db.First(&token, token.Id).Error)
					assert.Equal(t, 2000000-tc.wantCharge, user.Quota)
					assert.Equal(t, user.Quota, token.RemainQuota)
				})
			}
			t.Run("request and task retries reserve the new channel price", func(t *testing.T) {
				user := model.User{Username: "mapping_retry", Quota: 2000000, Status: common.UserStatusEnabled}
				require.NoError(t, db.Create(&user).Error)
				token := model.Token{UserId: user.Id, Key: "mapping-retry", RemainQuota: 2000000, Status: common.TokenStatusEnabled}
				require.NoError(t, db.Create(&token).Error)
				t.Cleanup(func() {
					require.NoError(t, db.Unscoped().Delete(&token).Error)
					require.NoError(t, db.Unscoped().Delete(&user).Error)
				})
				service.InitHttpClient()
				attempt := 0
				upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					attempt++
					if attempt == 1 {
						w.WriteHeader(http.StatusServiceUnavailable)
						return
					}
					var reservedUser model.User
					if assert.NoError(t, db.First(&reservedUser, user.Id).Error) {
						assert.Equal(t, 1000000, reservedUser.Quota, "reserve the higher retry price before contacting upstream")
					}
					w.Header().Set("Content-Type", "application/json")
					_, _ = w.Write([]byte(`{"id":"accepted"}`))
				}))
				t.Cleanup(upstream.Close)
				plugin, err := jsplugin.NewRegistry().Register(`
export const meta = {apiVersion:1,key:"mapping-retry",name:"Mapping Retry",version:"1.0.0",author:{name:"Test"},models:["mapping-alias"],fetchMode:"per_task"};
export function buildSubmitRequest(ctx) { return {url:ctx.baseUrl+"/submit",method:"POST",body:{model:ctx.upstreamModel},action:"text_to_video"}; }
export function parseSubmitResponse() { return {taskId:"accepted"}; }
export function buildQueryRequest() { return {}; }
export function parseTaskResult() { return {status:"SUCCESS"}; }
`, jsplugin.Options{})
				require.NoError(t, err)
				ctx, _ := gin.CreateTestContext(httptest.NewRecorder())
				ctx.Request = httptest.NewRequest(http.MethodPost, "/v1/videos", nil)
				ctx.Set(jsplugin.ContextKeyPinnedPlugin, jsplugin.PinnedPlugin{Plugin: plugin})
				ctx.Set("task_request", map[string]any{"prompt": "test"})
				ctx.Set("model_mapping", `{"mapping-base":"mapping-alias"}`)
				common.SetContextKey(ctx, constant.ContextKeyChannelBaseUrl, upstream.URL)
				common.SetContextKey(ctx, constant.ContextKeyChannelOtherSetting, dto.ChannelOtherSettings{ModelMappingPolicies: map[string]dto.ModelMappingPolicy{"mapping-base": {BillingSource: "upstream", StatisticsSource: "upstream"}}})
				info := &relaycommon.RelayInfo{OriginModelName: "mapping-base", UserId: user.Id, TokenId: token.Id, TokenKey: token.Key, UsingGroup: "default", UserGroup: "default", UserSetting: dto.UserSetting{BillingPreference: "wallet_only"}, TaskRelayInfo: &relaycommon.TaskRelayInfo{}}
				_, taskErr := relay.RelayTaskSubmit(ctx, info)
				require.NotNil(t, taskErr)
				require.Equal(t, http.StatusServiceUnavailable, taskErr.StatusCode)
				require.NotNil(t, info.Billing)
				assert.Equal(t, 500000, info.Billing.GetPreConsumedQuota())
				common.SetContextKey(ctx, constant.ContextKeyChannelOtherSetting, dto.ChannelOtherSettings{})
				result, taskErr := relay.RelayTaskSubmit(ctx, info)
				require.Nil(t, taskErr)
				require.NotNil(t, result)
				assert.Equal(t, 2, attempt)
				assert.Equal(t, 1000000, result.Quota)
				assert.Empty(t, info.StatisticsModelName)
				assert.Equal(t, "mapping-base", info.GetBillingModelName())
				require.NoError(t, service.SettleBilling(ctx, info, result.Quota))
				require.NoError(t, db.First(&user, user.Id).Error)
				require.NoError(t, db.First(&token, token.Id).Error)
				assert.Equal(t, 1000000, user.Quota)
				assert.Equal(t, user.Quota, token.RemainQuota)

				// HTTP and Responses websocket retries share this reservation path.
				common.SetContextKey(ctx, constant.ContextKeyChannelOtherSetting, dto.ChannelOtherSettings{ModelMappingPolicies: map[string]dto.ModelMappingPolicy{"mapping-base": {BillingSource: "upstream", StatisticsSource: "upstream"}}})
				retryInfo := &relaycommon.RelayInfo{OriginModelName: "mapping-base", UserId: user.Id, TokenId: token.Id, TokenKey: token.Key, UsingGroup: "default", UserGroup: "default", UserSetting: dto.UserSetting{BillingPreference: "wallet_only"}, ForcePreConsume: true}
				retryInfo.SetEstimatePromptTokens(100)
				price, err := helper.ModelPriceHelper(ctx, retryInfo, 100, &types.TokenCountMeta{})
				require.NoError(t, err)
				require.Nil(t, service.PreConsumeBilling(ctx, price.QuotaToPreConsume, retryInfo))
				assert.Equal(t, 200, retryInfo.Billing.GetPreConsumedQuota())
				common.SetContextKey(ctx, constant.ContextKeyChannelOtherSetting, dto.ChannelOtherSettings{})
				require.Nil(t, relay.PrepareModelMappingBillingForSelectedChannel(ctx, retryInfo))
				assert.Equal(t, "mapping-base", retryInfo.GetBillingModelName())
				assert.Empty(t, retryInfo.StatisticsModelName)
				assert.Equal(t, 400, retryInfo.Billing.GetPreConsumedQuota())
				require.NoError(t, db.First(&user, user.Id).Error)
				assert.Equal(t, 999600, user.Quota)
				require.NoError(t, service.SettleBilling(ctx, retryInfo, 0))
				require.NoError(t, db.First(&user, user.Id).Error)
				assert.Equal(t, 1000000, user.Quota)
			})
		})
	}
}

func TestModelMappingAccountingRejectsMissingPricesAndClearsRetryState(t *testing.T) {
	ctx, _ := gin.CreateTestContext(httptest.NewRecorder())
	ctx.Set("model_mapping", `{"mapping-alias":"missing-mapping-price"}`)
	common.SetContextKey(ctx, constant.ContextKeyChannelOtherSetting, dto.ChannelOtherSettings{ModelMappingPolicies: map[string]dto.ModelMappingPolicy{"mapping-alias": {BillingSource: "upstream", StatisticsSource: "upstream"}}})
	info := &relaycommon.RelayInfo{OriginModelName: "mapping-alias", UserSetting: dto.UserSetting{AcceptUnsetRatioModel: true}, UserGroup: "default", UsingGroup: "default"}
	_, err := helper.ModelPriceHelper(ctx, info, 100, &types.TokenCountMeta{})
	require.ErrorContains(t, err, "missing-mapping-price")
	ctx.Set("model_mapping", `{"mapping-alias":"cycle","cycle":"mapping-alias"}`)
	_, err = helper.ModelPriceHelper(ctx, info, 100, &types.TokenCountMeta{})
	require.ErrorContains(t, err, "model_mapping_contains_cycle")
	common.SetContextKey(ctx, constant.ContextKeyChannelOtherSetting, dto.ChannelOtherSettings{})
	info.MappingBillingModelName, info.StatisticsModelName = "previous-model", "previous-model"
	info.BillingModelName = "previous-model"
	info.TieredBillingSnapshot = &billingexpr.BillingSnapshot{BillingMode: "tiered_expr", ModelName: "previous-model"}
	_, err = helper.ModelPriceHelper(ctx, info, 100, &types.TokenCountMeta{})
	require.NoError(t, err)
	assert.Equal(t, "mapping-alias", info.GetBillingModelName())
	assert.Empty(t, info.StatisticsModelName)
	assert.False(t, info.MappingAccountingEnabled)
	assert.Nil(t, info.TieredBillingSnapshot)
	channel := model.Channel{ModelMapping: common.GetPointer(`{"alias":"model"}`), OtherSettings: `{"model_mapping_policies":{"alias":{"billing_source":"invalid"}}}`}
	require.ErrorContains(t, channel.ValidateSettings(), "invalid source")
}

func TestUpdateOptionRejectsInvalidTaskBillingExpressions(t *testing.T) {
	const pluginKey = "billing-save-probe"
	const modelName = "billing-save-model"
	source := `
export const meta = {
  apiVersion: 1, key: "billing-save-probe", name: "Billing Save Probe", version: "1.0.0", author: {name: "Test"},
  models: ["billing-save-model"], fetchMode: "per_task",
  usageSchema: {seconds: {type: "number", unit: "second"}}
};
export function buildSubmitRequest() { return {}; }
export function parseSubmitResponse() { return {}; }
export function buildQueryRequest() { return {}; }
export function parseTaskResult() { return {}; }
`
	_, err := jsplugin.DefaultRegistry.Register(source, jsplugin.Options{})
	require.NoError(t, err)
	t.Cleanup(func() { jsplugin.DefaultRegistry.Unregister(pluginKey) })

	tests := []struct {
		name       string
		expression string
		errorText  string
	}{
		{
			name:       "invalid syntax",
			expression: `tier("base",`,
			errorText:  "expr compile error",
		},
		{
			name:       "undeclared usage key",
			expression: `tier("base", u("clips") * 0.1)`,
			errorText:  `usage key \"clips\" is not declared`,
		},
	}

	for _, testCase := range tests {
		t.Run(testCase.name, func(t *testing.T) {
			expressions, marshalErr := common.Marshal(map[string]string{modelName: testCase.expression})
			require.NoError(t, marshalErr)
			body, marshalErr := common.Marshal(OptionUpdateRequest{
				Key:   "billing_setting.billing_expr",
				Value: string(expressions),
			})
			require.NoError(t, marshalErr)
			recorder := httptest.NewRecorder()
			context, _ := gin.CreateTestContext(recorder)
			context.Request = httptest.NewRequest(http.MethodPut, "/api/option/", strings.NewReader(string(body)))

			UpdateOption(context)

			assert.Equal(t, http.StatusOK, recorder.Code)
			assert.Contains(t, recorder.Body.String(), `"success":false`)
			assert.Contains(t, recorder.Body.String(), modelName)
			assert.Contains(t, recorder.Body.String(), testCase.errorText)
		})
	}
}

func TestUpdateOptionRejectsUsageExpressionWithoutTaskPlugin(t *testing.T) {
	const modelName = "billing-save-model-without-plugin"
	expressions, err := common.Marshal(map[string]string{
		modelName: `u("mode") == "std" ? 1 : 2`,
	})
	require.NoError(t, err)
	body, err := common.Marshal(OptionUpdateRequest{
		Key:   "billing_setting.billing_expr",
		Value: string(expressions),
	})
	require.NoError(t, err)
	recorder := httptest.NewRecorder()
	context, _ := gin.CreateTestContext(recorder)
	context.Request = httptest.NewRequest(
		http.MethodPut,
		"/api/option/",
		strings.NewReader(string(body)),
	)

	UpdateOption(context)

	assert.Equal(t, http.StatusOK, recorder.Code)
	assert.Contains(t, recorder.Body.String(), `"success":false`)
	assert.Contains(t, recorder.Body.String(), modelName)
	assert.Contains(t, recorder.Body.String(), "mode")
	assert.Contains(t, recorder.Body.String(), "no task plugin usage schema")
}

func TestUpdateOptionAliasBillingExprUsesPluginSchema(t *testing.T) {
	database := modelManagementDB(t, "sqlite", "")
	require.NoError(t, database.AutoMigrate(&model.Log{}))
	const pluginKey = "billing-alias-probe"
	source := `
export const meta = {
  apiVersion: 1, key: "billing-alias-probe", name: "Billing Alias Probe", version: "1.0.0", author: {name: "Test"},
  models: ["declared-model"], fetchMode: "per_task",
  usageSchema: {seconds: {type: "number", unit: "second"}, image_count: {type: "number", unit: "count"}},
  usageProfiles: [{models: ["declared-model"], schema: {seconds: {type: "number", unit: "second"}}}]
};
export function buildSubmitRequest() { return {}; }
export function parseSubmitResponse() { return {}; }
export function buildQueryRequest() { return {}; }
export function parseTaskResult() { return {}; }
`
	_, err := jsplugin.DefaultRegistry.Register(source, jsplugin.Options{})
	require.NoError(t, err)
	t.Cleanup(func() { jsplugin.DefaultRegistry.Unregister(pluginKey) })

	mapping := `{"alias-model":"declared-model"}`
	require.NoError(t, model.DB.Create(&model.Channel{
		Id:           1,
		Type:         54,
		Key:          "key-1",
		Status:       common.ChannelStatusEnabled,
		Name:         "ch-1",
		Group:        "default",
		Models:       "alias-model,declared-model",
		ModelMapping: &mapping,
	}).Error)
	model.InitChannelCache()

	saved := map[string]string{}
	require.NoError(t, config.GlobalConfig.SaveToDB(func(key, value string) error {
		saved[key] = value
		return nil
	}))
	t.Cleanup(func() {
		require.NoError(t, config.GlobalConfig.LoadFromDB(saved))
	})

	putExpr := func(modelName, expression string) *httptest.ResponseRecorder {
		t.Helper()
		expressions, marshalErr := common.Marshal(map[string]string{modelName: expression})
		require.NoError(t, marshalErr)
		body, marshalErr := common.Marshal(OptionUpdateRequest{
			Key:   "billing_setting.billing_expr",
			Value: string(expressions),
		})
		require.NoError(t, marshalErr)
		recorder := httptest.NewRecorder()
		context, _ := gin.CreateTestContext(recorder)
		context.Request = httptest.NewRequest(http.MethodPut, "/api/option/", strings.NewReader(string(body)))
		UpdateOption(context)
		return recorder
	}

	accepted := putExpr("alias-model", `u("seconds")`)
	assert.Equal(t, http.StatusOK, accepted.Code)
	assert.Contains(t, accepted.Body.String(), `"success":true`)

	rejectedKey := putExpr("alias-model", `u("image_count")`)
	assert.Equal(t, http.StatusOK, rejectedKey.Code)
	assert.Contains(t, rejectedKey.Body.String(), `"success":false`)
	assert.Contains(t, rejectedKey.Body.String(), `usage key \"image_count\" is not declared`)

	rejectedDeclared := putExpr("declared-model", `u("image_count")`)
	assert.Contains(t, rejectedDeclared.Body.String(), `"success":false`)
	assert.Contains(t, rejectedDeclared.Body.String(), `usage key \"image_count\" is not declared`)

	unresolvable := putExpr("unknown-alias-model", `u("seconds")`)
	assert.Equal(t, http.StatusOK, unresolvable.Code)
	assert.Contains(t, unresolvable.Body.String(), `"success":false`)
	assert.Contains(t, unresolvable.Body.String(), "no task plugin usage schema")
}

// Covers configuration persistence, validation, reservation and reconciliation
// through the same public entry points used by the relay.
func TestPreConsumePolicyDatabaseMatrix(t *testing.T) {
	previousConfig := config.GlobalConfig.ExportAllConfigs()
	previousUnit, previousBatch := common.QuotaPerUnit, common.BatchUpdateEnabled
	common.QuotaPerUnit, common.BatchUpdateEnabled = 500000, false
	t.Cleanup(func() {
		require.NoError(t, config.GlobalConfig.LoadFromDB(previousConfig))
		common.QuotaPerUnit, common.BatchUpdateEnabled = previousUnit, previousBatch
	})
	for _, dialect := range []struct{ kind, env string }{{"sqlite", ""}, {"mysql", "TEST_MYSQL_DSN"}, {"postgres", "TEST_POSTGRES_DSN"}} {
		t.Run(dialect.kind, func(t *testing.T) {
			if dialect.env != "" && os.Getenv(dialect.env) == "" {
				t.Skip("set " + dialect.env + " to run this database")
			}
			db := modelManagementDB(t, dialect.kind, os.Getenv(dialect.env))
			require.NoError(t, db.AutoMigrate(&model.Token{}))
			for key, value := range map[string]string{
				"quota_setting.trust_quota_usd":        "10.5",
				"quota_setting.pre_consume_multiplier": "1.5",
			} {
				var response struct{ Success bool }
				modelManagementRequest(t, UpdateOption, http.MethodPut, "/api/option/", OptionUpdateRequest{Key: key, Value: value}, &response)
				require.True(t, response.Success)
				var saved model.Option
				require.NoError(t, db.Where(&model.Option{Key: key}).First(&saved).Error)
				assert.Equal(t, value, saved.Value)
			}
			var savedOptions []model.Option
			require.NoError(t, db.Find(&savedOptions).Error)
			stored := map[string]string{}
			for _, option := range savedOptions {
				stored[option.Key] = option.Value
			}
			for range 2 {
				operation_setting.GetQuotaSetting().TrustQuotaUSD = 10
				operation_setting.GetQuotaSetting().PreConsumeMultiplier = 1
				require.NoError(t, config.GlobalConfig.LoadFromDB(stored))
				assert.Equal(t, 10.5, operation_setting.GetQuotaSetting().TrustQuotaUSD)
				assert.Equal(t, 1.5, operation_setting.GetQuotaSetting().PreConsumeMultiplier)
			}
			for _, tc := range []struct{ key, value string }{
				{"trust_quota_usd", "-1"}, {"trust_quota_usd", "NaN"}, {"trust_quota_usd", "+Inf"},
				{"pre_consume_multiplier", "0"}, {"pre_consume_multiplier", "-0.5"},
				{"pre_consume_multiplier", "NaN"}, {"pre_consume_multiplier", "Inf"},
				{"pre_consume_multiplier", "1e309"}, {"pre_consume_multiplier", ""},
			} {
				key := "quota_setting." + tc.key
				var response struct{ Success bool }
				modelManagementRequest(t, UpdateOption, http.MethodPut, "/api/option/", OptionUpdateRequest{Key: key, Value: tc.value}, &response)
				assert.False(t, response.Success, "%s=%q", key, tc.value)
				var saved model.Option
				require.NoError(t, db.Where(&model.Option{Key: key}).First(&saved).Error)
				assert.Equal(t, stored[key], saved.Value, "invalid saves must preserve the previous value")
			}
			require.NoError(t, config.GlobalConfig.LoadFromDB(map[string]string{
				"billing_setting.billing_mode":    `{"policy-model":"tiered_expr"}`,
				"billing_setting.billing_expr":    `{"policy-model":"tier(\"base\", p * 3 + c * 15)"}`,
				"group_ratio_setting.group_ratio": `{"default":1}`,
			}))
			cases := []struct {
				name                  string
				threshold, multiplier float64
				wallet, token         int
				force, unlimited      bool
				wantHeld              int
			}{
				{"above threshold", 10, 1, 5500000, 5500000, false, false, 0},
				{"custom threshold", 20, 1, 5500000, 5500000, false, false, 1500},
				{"zero disables bypass", 0, 1, 5500000, 5500000, false, false, 1500},
				{"wallet equals threshold", 10, 1, 5000000, 5500000, false, false, 1500},
				{"token equals threshold", 10, 1, 5500000, 5000000, false, false, 1500},
				{"fractional threshold", 10.5, 1, 5250001, 5250001, false, false, 0},
				{"unlimited token", 10, 1, 5500000, 0, false, true, 0},
				{"forced reservation", 10, 1, 5500000, 5500000, true, false, 1500},
				{"half input cost", 0, 0.5, 100000, 100000, false, false, 750},
				{"fractional multiple refunds excess", 0, 2.5, 100000, 100000, false, false, 3750},
			}
			for i, tc := range cases {
				t.Run(tc.name, func(t *testing.T) {
					require.NoError(t, model.UpdateOption("quota_setting.trust_quota_usd", strconv.FormatFloat(tc.threshold, 'f', -1, 64)))
					require.NoError(t, model.UpdateOption("quota_setting.pre_consume_multiplier", strconv.FormatFloat(tc.multiplier, 'f', -1, 64)))
					user := model.User{Username: fmt.Sprintf("policy-user-%d", i), Quota: tc.wallet, Group: "default", AffCode: fmt.Sprintf("policy-aff-%d", i)}
					require.NoError(t, db.Create(&user).Error)
					token := model.Token{UserId: user.Id, Key: fmt.Sprintf("policy-token-%d", i), RemainQuota: tc.token, UnlimitedQuota: tc.unlimited}
					require.NoError(t, db.Create(&token).Error)
					ctx, _ := gin.CreateTestContext(httptest.NewRecorder())
					ctx.Request = httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil)
					ctx.Set("token_quota", tc.token)
					info := &relaycommon.RelayInfo{UserId: user.Id, TokenId: token.Id, TokenKey: token.Key, TokenUnlimited: tc.unlimited, ForcePreConsume: tc.force, OriginModelName: "policy-model", UserGroup: "default", UsingGroup: "default", BillingRequestInput: &billingexpr.RequestInput{}}
					info.UserSetting.BillingPreference = "wallet_only"
					price, err := helper.ModelPriceHelper(ctx, info, 1000, &types.TokenCountMeta{MaxTokens: 10000})
					require.NoError(t, err)
					require.Nil(t, service.PreConsumeBilling(ctx, price.QuotaToPreConsume, info))
					assert.Equal(t, tc.wantHeld, info.FinalPreConsumedQuota)
					require.NoError(t, db.First(&user, user.Id).Error)
					assert.Equal(t, tc.wallet-tc.wantHeld, user.Quota)
					if !tc.unlimited {
						require.NoError(t, db.First(&token, token.Id).Error)
						assert.Equal(t, tc.token-tc.wantHeld, token.RemainQuota)
					}
					_, actual, _ := service.TryTieredSettle(info, billingexpr.TokenParams{P: 1000, C: 100, Len: 1000})
					assert.Equal(t, 2250, actual)
					require.NoError(t, info.Billing.Settle(actual))
					require.NoError(t, info.Billing.Settle(actual))
					require.NoError(t, db.First(&user, user.Id).Error)
					assert.Equal(t, tc.wallet-actual, user.Quota)
					if !tc.unlimited {
						require.NoError(t, db.First(&token, token.Id).Error)
						assert.Equal(t, tc.token-actual, token.RemainQuota)
					}
				})
			}
		})
	}
}

func TestPreConsumeMultiplierRejectsInvalidRuntimeAndOverflow(t *testing.T) {
	previous := config.GlobalConfig.ExportAllConfigs()
	t.Cleanup(func() { require.NoError(t, config.GlobalConfig.LoadFromDB(previous)) })
	require.NoError(t, config.GlobalConfig.LoadFromDB(map[string]string{
		"billing_setting.billing_mode":    `{"policy-overflow":"tiered_expr"}`,
		"billing_setting.billing_expr":    `{"policy-overflow":"tier(\"base\", p * 3)"}`,
		"group_ratio_setting.group_ratio": `{"default":1}`,
	}))
	for _, multiplier := range []float64{0, -0.5, math.NaN(), math.Inf(1), math.MaxFloat64} {
		operation_setting.GetQuotaSetting().PreConsumeMultiplier = multiplier
		ctx, _ := gin.CreateTestContext(httptest.NewRecorder())
		ctx.Request = httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil)
		info := &relaycommon.RelayInfo{OriginModelName: "policy-overflow", UserGroup: "default", UsingGroup: "default", BillingRequestInput: &billingexpr.RequestInput{}}
		_, err := helper.ModelPriceHelper(ctx, info, 1000, &types.TokenCountMeta{})
		require.Error(t, err)
		assert.Nil(t, info.Billing)
	}
}
