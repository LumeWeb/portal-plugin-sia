package quota

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
	quotaCore "go.lumeweb.com/portal-plugin-quota/core"
	pluginCore "go.lumeweb.com/portal-plugin-sia/core"
	"go.lumeweb.com/portal-plugin-sia/internal"
	"go.lumeweb.com/portal-plugin-sia/internal/config"
	siaDB "go.lumeweb.com/portal-plugin-sia/internal/db"
	"go.lumeweb.com/portal-plugin-sia/internal/db/migrations"
	"go.lumeweb.com/portal-plugin-sia/internal/service/sia"
	"go.lumeweb.com/portal-plugin-sia/internal/testing/mocks"
	"go.lumeweb.com/portal-plugin-sia/internal/testing/util"
	"go.lumeweb.com/portal/core"
	coreTesting "go.lumeweb.com/portal/core/testing"
	"go.sia.tech/core/types"
	"go.sia.tech/indexd/accounts"
	"go.sia.tech/indexd/contracts"
	"go.uber.org/zap"
	"gorm.io/gorm"
)

type mockConfigManager struct {
	mock.Mock
}

func (m *mockConfigManager) Config() interface{} {
	return nil
}

func (m *mockConfigManager) DB() *gorm.DB {
	return nil
}

func (m *mockConfigManager) ResolveEffectiveLimits(ctx context.Context, userID uint) (*quotaCore.EffectiveLimits, error) {
	args := m.Called(ctx, userID)
	if args.Get(0) != nil {
		return args.Get(0).(*quotaCore.EffectiveLimits), args.Error(1)
	}
	return nil, args.Error(1)
}

func (m *mockConfigManager) ResolveEffectiveLimitsBatch(ctx context.Context, userIDs []uint) (map[uint]*quotaCore.EffectiveLimits, error) {
	return nil, nil
}

func (m *mockConfigManager) ResolveEffectiveLimitsBatchReadOnly(ctx context.Context, userIDs []uint) (map[uint]*quotaCore.EffectiveLimits, error) {
	return nil, nil
}

func (m *mockConfigManager) GetExcludedFromHealthReports(ctx context.Context, userIDs []uint) (map[uint]bool, error) {
	return nil, nil
}

func (m *mockConfigManager) GetUserQuotaConfig(ctx context.Context, userID uint) (*quotaCore.UserQuotaConfig, error) {
	return nil, nil
}

func (m *mockConfigManager) GetPolicyEnforcer(ctx context.Context, userID uint) (quotaCore.PolicyEnforcer, error) {
	return nil, nil
}

func (m *mockConfigManager) GetUserAllowanceGrants(ctx context.Context, userID uint) ([]*quotaCore.AllowanceGrant, error) {
	return nil, nil
}

func (m *mockConfigManager) GetUserAllowanceGrantsByType(ctx context.Context, userID uint, grantType quotaCore.GrantType) ([]*quotaCore.AllowanceGrant, error) {
	return nil, nil
}

const testBandwidthBytesPerSec = 125_000_000

func newTestConfigManager(userID uint, storageLimitBytes uint64) *mockConfigManager {
	cm := &mockConfigManager{}
	cm.On("ResolveEffectiveLimits", mock.Anything, userID).Return(&quotaCore.EffectiveLimits{
		BandwidthBytesPerSec:  testBandwidthBytesPerSec,
		HasStorageLimitConfig: true,
		StorageLimitConfig: &quotaCore.Limit{
			Bytes: storageLimitBytes,
		},
	}, nil)
	return cm
}

func baseQuotaTestOptions() coreTesting.TestContextBuilderOption {
	return coreTesting.CombineOptions(
		util.GetProtocolMock(),
		coreTesting.WithProtocolConfig(internal.ProtocolName, &config.ProtocolConfig{
			AppURL: "http://localhost:8081",
		}),
		coreTesting.WithSQLitePluginMigrations("sia", migrations.GetSQLite()),
	)
}

func QuotaTestOptions() coreTesting.TestContextBuilderOption {
	return coreTesting.CombineOptions(
		baseQuotaTestOptions(),
		coreTesting.WithServiceFactory(pluginCore.SIA_SERVICE, sia.NewSiaService),
		coreTesting.WithServiceFactory(pluginCore.QUOTA_SERVICE, NewQuotaService),
	)
}

func quotaTestOptionsWithMockAdmin(t *testing.T) (coreTesting.TestContextBuilderOption, *mocks.MockAdminClient) {
	mockAdmin := mocks.NewMockAdminClient(t)
	return coreTesting.CombineOptions(
		baseQuotaTestOptions(),
		coreTesting.WithServiceFactory(pluginCore.SIA_SERVICE, func() (core.Service, []core.ContextBuilderOption, error) {
			return sia.NewSiaServiceWithAdminClient(mockAdmin)
		}),
		coreTesting.WithServiceFactory(pluginCore.QUOTA_SERVICE, NewQuotaService),
	), mockAdmin
}

func quotaTestOptionsWithMockAdminAndQuotaCore(t *testing.T) (coreTesting.TestContextBuilderOption, *mocks.MockAdminClient) {
	mockAdmin := mocks.NewMockAdminClient(t)
	return coreTesting.CombineOptions(
		baseQuotaTestOptions(),
		coreTesting.WithServiceFactory(pluginCore.SIA_SERVICE, func() (core.Service, []core.ContextBuilderOption, error) {
			return sia.NewSiaServiceWithAdminClient(mockAdmin)
		}),
		coreTesting.WithServiceFactory(pluginCore.QUOTA_SERVICE, NewQuotaService),
		coreTesting.WithMockServiceFactory(quotaCore.QUOTA_SERVICE, quotaCore.NewMockQuotaService, quotaCore.QuotaConfig{}),
	), mockAdmin
}

func quotaTestOptionsWithMockAdminAndQuotaCoreHandle(t *testing.T) (coreTesting.TestContextBuilderOption, *mocks.MockAdminClient, *quotaCore.MockQuotaService) {
	mockAdmin := mocks.NewMockAdminClient(t)
	mockQuotaSvc := quotaCore.NewMockQuotaService(t)
	return coreTesting.CombineOptions(
		baseQuotaTestOptions(),
		coreTesting.WithServiceFactory(pluginCore.SIA_SERVICE, func() (core.Service, []core.ContextBuilderOption, error) {
			return sia.NewSiaServiceWithAdminClient(mockAdmin)
		}),
		coreTesting.WithServiceFactory(pluginCore.QUOTA_SERVICE, NewQuotaService),
		coreTesting.WithServiceFactory(quotaCore.QUOTA_SERVICE, func() (core.Service, []core.ContextBuilderOption, error) {
			return mockQuotaSvc, nil, nil
		}),
	), mockAdmin, mockQuotaSvc
}

func TestProvisionAccount_Success(t *testing.T) {
	opts, mockAdmin := quotaTestOptionsWithMockAdmin(t)

	mockAdmin.EXPECT().PutQuota(mock.Anything, "user-1", mock.MatchedBy(func(req accounts.PutQuotaRequest) bool {
		return req.MaxPinnedData == internal.MaxPinnedDataSafeForJS
	})).Return(nil)
	mockAdmin.EXPECT().AddAppConnectKey(mock.Anything, mock.AnythingOfType("accounts.AppConnectKeyRequest")).Return(accounts.ConnectKey{
		Key: "test-connect-key",
	}, nil)

	coreTesting.RunTestCaseWithDB(t, func(tb coreTesting.TB, ctx coreTesting.TestContext) {
		mockUserSvc := core.GetService[*coreTesting.MockUserService](ctx, core.USER_SERVICE)
		mockUserSvc.EXPECT().IsAccountVerified(mock.Anything, uint(1)).Return(true, nil).Maybe()

		quotaSvc := core.GetService[pluginCore.QuotaService](ctx, pluginCore.QUOTA_SERVICE)
		err := quotaSvc.ProvisionAccount(context.Background(), 1)

		require.NoError(tb, err)
	}, opts)
}

func TestProvisionAccount_UsesPlanBandwidth(t *testing.T) {
	opts, mockAdmin, mockQuotaSvc := quotaTestOptionsWithMockAdminAndQuotaCoreHandle(t)

	userID := uint(2)
	expectedFundTargetBytes := internal.BandwidthBytesPerInterval(testBandwidthBytesPerSec)

	mockQuotaSvc.EXPECT().GetConfigManager().Return(newTestConfigManager(userID, 120*1<<30)).Once()

	mockAdmin.EXPECT().PutQuota(mock.Anything, "user-2", mock.MatchedBy(func(req accounts.PutQuotaRequest) bool {
		return req.FundTargetBytes != nil && *req.FundTargetBytes == expectedFundTargetBytes
	})).Return(nil).Once()
	mockAdmin.EXPECT().AddAppConnectKey(mock.Anything, mock.AnythingOfType("accounts.AppConnectKeyRequest")).Return(accounts.ConnectKey{
		Key: "test-connect-key",
	}, nil).Once()

	coreTesting.RunTestCaseWithDB(t, func(tb coreTesting.TB, ctx coreTesting.TestContext) {
		mockUserSvc := core.GetService[*coreTesting.MockUserService](ctx, core.USER_SERVICE)
		mockUserSvc.EXPECT().IsAccountVerified(mock.Anything, userID).Return(true, nil).Maybe()

		quotaSvc := core.GetService[pluginCore.QuotaService](ctx, pluginCore.QUOTA_SERVICE)
		quotaSvc.(*QuotaService).activeContractCount.Store(1)
		require.NoError(tb, quotaSvc.ProvisionAccount(context.Background(), userID))
	}, opts)
}

func TestProvisionAccount_UnverifiedUser(t *testing.T) {
	opts, mockAdmin := quotaTestOptionsWithMockAdmin(t)
	mockAdmin.EXPECT().PutQuota(mock.Anything, mock.Anything, mock.Anything).Return(nil).Maybe()

	coreTesting.RunTestCaseWithDB(t, func(tb coreTesting.TB, ctx coreTesting.TestContext) {
		mockUserSvc := core.GetService[*coreTesting.MockUserService](ctx, core.USER_SERVICE)
		mockUserSvc.EXPECT().IsAccountVerified(mock.Anything, uint(1)).Return(false, nil).Maybe()

		quotaSvc := core.GetService[pluginCore.QuotaService](ctx, pluginCore.QUOTA_SERVICE)
		err := quotaSvc.ProvisionAccount(context.Background(), 1)

		assert.Error(tb, err)
		assert.ErrorIs(tb, err, ErrAccountNotVerified)
	}, opts)
}

func TestEnforceFundingTarget_NoAccount(t *testing.T) {
	coreTesting.RunTestCaseWithDB(t, func(tb coreTesting.TB, ctx coreTesting.TestContext) {
		quotaSvc := core.GetService[pluginCore.QuotaService](ctx, pluginCore.QUOTA_SERVICE)

		err := quotaSvc.EnforceFundingTarget(context.Background(), 999)

		assert.NoError(tb, err)
	}, QuotaTestOptions())
}

func TestSyncFunding_NoAdminClient(t *testing.T) {
	coreTesting.RunTestCaseWithDB(t, func(tb coreTesting.TB, ctx coreTesting.TestContext) {
		quotaSvc := core.GetService[pluginCore.QuotaService](ctx, pluginCore.QUOTA_SERVICE)

		err := quotaSvc.SyncFunding(context.Background())

		assert.NoError(tb, err)
	}, QuotaTestOptions())
}

func TestSyncFunding_PoolEventAttributed(t *testing.T) {
	opts, mockAdmin := quotaTestOptionsWithMockAdmin(t)

	quotaKey := "user-42"
	poolID := 42
	poolEvent := accounts.FundingEvent{
		ID:                     100,
		HostKey:                types.PublicKey{0x01},
		AmountSC:               types.NewCurrency64(1000),
		EstimatedUploadBytes:   5000,
		EstimatedDownloadBytes: 3000,
		FundType:               accounts.FundingTypePool,
		PoolID:                 &poolID,
		QuotaName:              &quotaKey,
		CreatedAt:              time.Now(),
	}

	mockAdmin.EXPECT().FundingEvents(mock.Anything, mock.Anything, mock.Anything).Return([]accounts.FundingEvent{poolEvent}, nil).Once()
	mockAdmin.EXPECT().FundingEvents(mock.Anything, mock.Anything, mock.Anything).Return([]accounts.FundingEvent{}, nil).Maybe()
	mockAdmin.EXPECT().Contracts(mock.Anything, mock.Anything).Return([]contracts.Contract{{}}, nil).Maybe()

	coreTesting.RunTestCaseWithDB(t, func(tb coreTesting.TB, ctx coreTesting.TestContext) {
		// Ensure a funding cursor row exists
		cursor := &siaDB.FundingCursor{
			ID:                 1,
			LastFundingEventID: 0,
			LastFundingEventAt: time.Time{},
		}
		ctx.DB().Where("id = ?", 1).FirstOrCreate(cursor)

		// Create a SiaAccount with matching QuotaKey
		account := &siaDB.SiaAccount{
			UserID:   42,
			QuotaKey: quotaKey,
		}
		ctx.DB().Create(account)

		quotaSvc := core.GetService[pluginCore.QuotaService](ctx, pluginCore.QUOTA_SERVICE)
		err := quotaSvc.SyncFunding(context.Background())

		assert.NoError(tb, err)

		// Verify the global cursor advanced past the pool event
		var updatedCursor siaDB.FundingCursor
		err = ctx.DB().Where("id = ?", 1).First(&updatedCursor).Error
		require.NoError(tb, err)
		assert.Equal(tb, int64(100), updatedCursor.LastFundingEventID, "cursor should advance past pool event")

		// Verify the SiaAccount was updated with the event tracking
		var updatedAccount siaDB.SiaAccount
		err = ctx.DB().Where("quota_key = ?", quotaKey).First(&updatedAccount).Error
		require.NoError(tb, err)
		assert.Equal(tb, int64(100), updatedAccount.LastFundingEventID, "account should track the pool event ID")
		require.NotNil(tb, updatedAccount.LastFundingEventAt)
	}, opts)
}

func TestProvisionAccount_DatabaseIntegration(t *testing.T) {
	coreTesting.RunTestCaseWithDB(t, func(tb coreTesting.TB, ctx coreTesting.TestContext) {
		logger := ctx.Logger()

		account := &siaDB.SiaAccount{
			UserID:     1,
			ConnectKey: "test-connect-key",
		}
		err := ctx.DB().Create(account).Error
		assert.NoError(tb, err)

		var retrieved siaDB.SiaAccount
		err = ctx.DB().Where("user_id = ?", 1).First(&retrieved).Error
		assert.NoError(tb, err)
		assert.Equal(tb, "test-connect-key", retrieved.ConnectKey)

		logger.Debug("Database integration test passed", zap.Uint("userID", retrieved.UserID))
	}, QuotaTestOptions())
}

func TestEnforceFundingTarget_WithAccountNoQuotaKey(t *testing.T) {
	coreTesting.RunTestCaseWithDB(t, func(tb coreTesting.TB, ctx coreTesting.TestContext) {
		account := &siaDB.SiaAccount{
			UserID:     100,
			ConnectKey: "test-key-100",
			QuotaKey:   "",
		}
		err := ctx.DB().Create(account).Error
		assert.NoError(tb, err)

		quotaSvc := core.GetService[pluginCore.QuotaService](ctx, pluginCore.QUOTA_SERVICE)
		err = quotaSvc.EnforceFundingTarget(context.Background(), 100)

		assert.NoError(tb, err)
	}, QuotaTestOptions())
}

func TestEnforceFundingTarget_AppliesCalculateFundTargetBytes(t *testing.T) {
	opts, mockAdmin, mockQuotaSvc := quotaTestOptionsWithMockAdminAndQuotaCoreHandle(t)

	userID := uint(200)
	quotaKey := "user-200"
	storageLimitBytes := uint64(120 * 1 << 30) // 120 GiB
	expectedUserTargetBytes := internal.BandwidthBytesPerInterval(testBandwidthBytesPerSec)
	expectedFundTargetBytes := internal.CalculateFundTargetBytes(1, expectedUserTargetBytes)

	// mock config manager returns limits with a known storage config
	mockCM := newTestConfigManager(userID, storageLimitBytes)

	mockQuotaSvc.EXPECT().GetConfigManager().Return(mockCM).Maybe()
	mockQuotaSvc.EXPECT().CheckStorageQuota(mock.Anything, mock.Anything, mock.Anything).Return(quotaCore.QuotaCheckResult{Allowed: true}, nil).Maybe()
	mockQuotaSvc.EXPECT().CheckUploadQuota(mock.Anything, mock.Anything, mock.Anything).Return(quotaCore.QuotaCheckResult{Allowed: true}, nil).Maybe()
	mockQuotaSvc.EXPECT().CheckDownloadQuota(mock.Anything, mock.Anything, mock.Anything).Return(quotaCore.QuotaCheckResult{Allowed: true}, nil).Maybe()

	// UpdateFundTargetBytes reads existing quota first (PutQuota is full replace).
	// Simulate an older account provisioned above the wasm SDK's safe integer
	// range; the rewrite must clamp it.
	mockAdmin.EXPECT().Quota(mock.Anything, quotaKey).Return(accounts.Quota{
		Key:           quotaKey,
		Description:   "test quota",
		MaxPinnedData: internal.MaxPinnedDataSafeForJS + 1,
	}, nil).Maybe()

	// capture the PutQuota request to verify FundTargetBytes and the clamp
	mockAdmin.EXPECT().PutQuota(mock.Anything, quotaKey, mock.MatchedBy(func(req accounts.PutQuotaRequest) bool {
		return req.FundTargetBytes != nil &&
			*req.FundTargetBytes == expectedFundTargetBytes &&
			req.MaxPinnedData == internal.MaxPinnedDataSafeForJS
	})).Return(nil).Once()

	coreTesting.RunTestCaseWithDB(t, func(tb coreTesting.TB, ctx coreTesting.TestContext) {
		account := &siaDB.SiaAccount{
			UserID:   userID,
			QuotaKey: quotaKey,
		}
		err := ctx.DB().Create(account).Error
		assert.NoError(tb, err)

		quotaSvc := core.GetService[pluginCore.QuotaService](ctx, pluginCore.QUOTA_SERVICE)
		// Simulate SyncFunding having cached 1 active contract
		quotaSvc.(*QuotaService).activeContractCount.Store(1)
		err = quotaSvc.EnforceFundingTarget(context.Background(), userID)
		assert.NoError(tb, err)
	}, opts)
}

func TestConnectQuotaCheck_NoAccount(t *testing.T) {
	coreTesting.RunTestCaseWithDB(t, func(tb coreTesting.TB, ctx coreTesting.TestContext) {
		quotaSvc := core.GetService[pluginCore.QuotaService](ctx, pluginCore.QUOTA_SERVICE)

		result, err := quotaSvc.ConnectQuotaCheck(context.Background(), 999)

		assert.Error(tb, err)
		assert.Contains(tb, err.Error(), "failed to get sia account")
		assert.Nil(tb, result)
	}, QuotaTestOptions())
}

func TestConnectQuotaCheck_FundTargetBytesZero(t *testing.T) {
	coreTesting.RunTestCaseWithDB(t, func(tb coreTesting.TB, ctx coreTesting.TestContext) {
		account := &siaDB.SiaAccount{
			UserID:          1,
			ConnectKey:      "test-key-zero",
			FundTargetBytes: 0,
		}
		err := ctx.DB().Create(account).Error
		require.NoError(tb, err)

		quotaSvc := core.GetService[pluginCore.QuotaService](ctx, pluginCore.QUOTA_SERVICE)
		result, err := quotaSvc.ConnectQuotaCheck(context.Background(), 1)

		require.NoError(tb, err)
		assert.False(tb, result.HasQuota)
	}, QuotaTestOptions())
}

func TestConnectQuotaCheck_UploadQuotaExceeded(t *testing.T) {
	opts, _ := quotaTestOptionsWithMockAdminAndQuotaCore(t)

	coreTesting.RunTestCaseWithDB(t, func(tb coreTesting.TB, ctx coreTesting.TestContext) {
		account := &siaDB.SiaAccount{
			UserID:          1,
			ConnectKey:      "test-key-upload-exceeded",
			FundTargetBytes: 1 << 30,
		}
		err := ctx.DB().Create(account).Error
		require.NoError(tb, err)

		mockQS := core.GetService[*quotaCore.MockQuotaService](ctx, quotaCore.QUOTA_SERVICE)
		mockQS.EXPECT().GetConfigManager().Return(newTestConfigManager(1, 120*1<<30)).Once()
		mockQS.EXPECT().CheckUploadQuota(mock.Anything, mock.AnythingOfType("uint"), mock.AnythingOfType("uint64"), mock.Anything).Return(quotaCore.QuotaCheckResult{
			Allowed: false,
		}, nil).Maybe()
		mockQS.EXPECT().CheckDownloadQuota(mock.Anything, mock.AnythingOfType("uint"), mock.AnythingOfType("uint64"), mock.Anything).Return(quotaCore.QuotaCheckResult{
			Allowed: true,
		}, nil).Maybe()

		quotaSvc := core.GetService[pluginCore.QuotaService](ctx, pluginCore.QUOTA_SERVICE)
		result, err := quotaSvc.ConnectQuotaCheck(context.Background(), 1)

		require.NoError(tb, err)
		assert.False(tb, result.HasQuota)
	}, opts)
}

func TestConnectQuotaCheck_DownloadQuotaExceeded(t *testing.T) {
	opts, _ := quotaTestOptionsWithMockAdminAndQuotaCore(t)

	coreTesting.RunTestCaseWithDB(t, func(tb coreTesting.TB, ctx coreTesting.TestContext) {
		account := &siaDB.SiaAccount{
			UserID:          1,
			ConnectKey:      "test-key-download-exceeded",
			FundTargetBytes: 1 << 30,
		}
		err := ctx.DB().Create(account).Error
		require.NoError(tb, err)

		mockQS := core.GetService[*quotaCore.MockQuotaService](ctx, quotaCore.QUOTA_SERVICE)
		mockQS.EXPECT().GetConfigManager().Return(newTestConfigManager(1, 120*1<<30)).Once()
		mockQS.EXPECT().CheckUploadQuota(mock.Anything, mock.AnythingOfType("uint"), mock.AnythingOfType("uint64"), mock.Anything).Return(quotaCore.QuotaCheckResult{
			Allowed: true,
		}, nil).Maybe()
		mockQS.EXPECT().CheckDownloadQuota(mock.Anything, mock.AnythingOfType("uint"), mock.AnythingOfType("uint64"), mock.Anything).Return(quotaCore.QuotaCheckResult{
			Allowed: false,
		}, nil).Maybe()

		quotaSvc := core.GetService[pluginCore.QuotaService](ctx, pluginCore.QUOTA_SERVICE)
		result, err := quotaSvc.ConnectQuotaCheck(context.Background(), 1)

		require.NoError(tb, err)
		assert.False(tb, result.HasQuota)
	}, opts)
}

func TestConnectQuotaCheck_Success(t *testing.T) {
	opts, _ := quotaTestOptionsWithMockAdminAndQuotaCore(t)

	coreTesting.RunTestCaseWithDB(t, func(tb coreTesting.TB, ctx coreTesting.TestContext) {
		account := &siaDB.SiaAccount{
			UserID:          1,
			ConnectKey:      "test-key-success",
			FundTargetBytes: 1 << 30,
		}
		err := ctx.DB().Create(account).Error
		require.NoError(tb, err)

		mockQS := core.GetService[*quotaCore.MockQuotaService](ctx, quotaCore.QUOTA_SERVICE)
		mockQS.EXPECT().GetConfigManager().Return(newTestConfigManager(1, 120*1<<30)).Once()
		mockQS.EXPECT().CheckUploadQuota(mock.Anything, uint(1), mock.AnythingOfType("uint64"), mock.Anything).Return(quotaCore.QuotaCheckResult{
			Allowed: true,
		}, nil).Maybe()
		mockQS.EXPECT().CheckDownloadQuota(mock.Anything, uint(1), mock.AnythingOfType("uint64"), mock.Anything).Return(quotaCore.QuotaCheckResult{
			Allowed: true,
		}, nil).Maybe()

		quotaSvc := core.GetService[pluginCore.QuotaService](ctx, pluginCore.QUOTA_SERVICE)
		result, err := quotaSvc.ConnectQuotaCheck(context.Background(), 1)

		require.NoError(tb, err)
		assert.True(tb, result.HasQuota)
	}, opts)
}

// Regression: all of a user's apps share one user-<id> quota, so the fund
// target must not be multiplied by app count.
func TestEnforceFundingTarget_IgnoresAppCount(t *testing.T) {
	opts, mockAdmin, mockQuotaSvc := quotaTestOptionsWithMockAdminAndQuotaCoreHandle(t)

	userID := uint(300)
	quotaKey := "user-300"
	storageLimitBytes := uint64(120 * 1 << 30) // 120 GiB

	// Three connected apps still get the single shared user budget.
	expectedUserTargetBytes := internal.BandwidthBytesPerInterval(testBandwidthBytesPerSec)
	expectedFundTargetBytes := internal.CalculateFundTargetBytes(1, expectedUserTargetBytes)

	mockCM := newTestConfigManager(userID, storageLimitBytes)

	mockQuotaSvc.EXPECT().GetConfigManager().Return(mockCM).Maybe()
	mockQuotaSvc.EXPECT().CheckStorageQuota(mock.Anything, mock.Anything, mock.Anything).Return(quotaCore.QuotaCheckResult{Allowed: true}, nil).Maybe()
	mockQuotaSvc.EXPECT().CheckUploadQuota(mock.Anything, mock.Anything, mock.Anything).Return(quotaCore.QuotaCheckResult{Allowed: true}, nil).Maybe()
	mockQuotaSvc.EXPECT().CheckDownloadQuota(mock.Anything, mock.Anything, mock.Anything).Return(quotaCore.QuotaCheckResult{Allowed: true}, nil).Maybe()

	mockAdmin.EXPECT().Quota(mock.Anything, quotaKey).Return(accounts.Quota{
		Key:         quotaKey,
		Description: "test quota",
	}, nil).Maybe()

	mockAdmin.EXPECT().PutQuota(mock.Anything, quotaKey, mock.MatchedBy(func(req accounts.PutQuotaRequest) bool {
		return req.FundTargetBytes != nil && *req.FundTargetBytes == expectedFundTargetBytes
	})).Return(nil).Once()

	coreTesting.RunTestCaseWithDB(t, func(tb coreTesting.TB, ctx coreTesting.TestContext) {
		account := &siaDB.SiaAccount{
			UserID:   userID,
			QuotaKey: quotaKey,
		}
		err := ctx.DB().Create(account).Error
		assert.NoError(tb, err)

		for i := 0; i < 3; i++ {
			key := siaDB.DBAccountKeyFromPublicKey(types.GeneratePrivateKey().PublicKey())
			require.NoError(tb, ctx.DB().Create(&siaDB.SiaAppAccount{
				SiaAccountID: account.ID,
				AccountKey:   key,
			}).Error)
		}

		quotaSvc := core.GetService[pluginCore.QuotaService](ctx, pluginCore.QUOTA_SERVICE)
		quotaSvc.(*QuotaService).activeContractCount.Store(1)
		err = quotaSvc.EnforceFundingTarget(context.Background(), userID)
		assert.NoError(tb, err)
	}, opts)
}

// Regression: the connect check predicts one user-wide bandwidth budget, not
// one per connected app.
func TestConnectQuotaCheck_AppCountDoesNotScalePrediction(t *testing.T) {
	opts, _ := quotaTestOptionsWithMockAdminAndQuotaCore(t)

	userID := uint(1)
	connectKey := "test-key-multi-app"

	coreTesting.RunTestCaseWithDB(t, func(tb coreTesting.TB, ctx coreTesting.TestContext) {
		account := &siaDB.SiaAccount{
			UserID:          userID,
			ConnectKey:      connectKey,
			FundTargetBytes: 1 << 30,
		}
		err := ctx.DB().Create(account).Error
		require.NoError(tb, err)

		// Register 2 existing app accounts
		key1 := siaDB.DBAccountKeyFromPublicKey(types.GeneratePrivateKey().PublicKey())
		key2 := siaDB.DBAccountKeyFromPublicKey(types.GeneratePrivateKey().PublicKey())
		require.NoError(tb, ctx.DB().Create(&siaDB.SiaAppAccount{
			SiaAccountID: account.ID,
			AccountKey:   key1,
		}).Error)
		require.NoError(tb, ctx.DB().Create(&siaDB.SiaAppAccount{
			SiaAccountID: account.ID,
			AccountKey:   key2,
		}).Error)

		// Two existing apps must not increase the prediction: all apps
		// share the same user quota.
		expectedUploadBytes, expectedDownloadBytes := internal.PredictedBandwidthBytes(testBandwidthBytesPerSec)

		mockQS := core.GetService[*quotaCore.MockQuotaService](ctx, quotaCore.QUOTA_SERVICE)
		mockQS.EXPECT().GetConfigManager().Return(newTestConfigManager(userID, 120*1<<30)).Once()
		mockQS.EXPECT().CheckUploadQuota(mock.Anything, userID, expectedUploadBytes, mock.Anything).Return(quotaCore.QuotaCheckResult{
			Allowed: true,
		}, nil).Once()
		mockQS.EXPECT().CheckDownloadQuota(mock.Anything, userID, expectedDownloadBytes, mock.Anything).Return(quotaCore.QuotaCheckResult{
			Allowed: true,
		}, nil).Once()

		quotaSvc := core.GetService[pluginCore.QuotaService](ctx, pluginCore.QUOTA_SERVICE)
		result, err := quotaSvc.ConnectQuotaCheck(context.Background(), userID)

		require.NoError(tb, err)
		assert.True(tb, result.HasQuota)
	}, opts)
}

// Regression: a one-off enforcement for a user with existing apps still uses
// the single shared user budget.
func TestEnforceFundingTarget_OneOffCall_IgnoresAppAccounts(t *testing.T) {
	opts, mockAdmin, mockQuotaSvc := quotaTestOptionsWithMockAdminAndQuotaCoreHandle(t)

	userID := uint(500)
	quotaKey := "user-500"
	storageLimitBytes := uint64(120 * 1 << 30)

	mockCM := newTestConfigManager(userID, storageLimitBytes)

	mockQuotaSvc.EXPECT().GetConfigManager().Return(mockCM).Maybe()
	mockQuotaSvc.EXPECT().CheckStorageQuota(mock.Anything, mock.Anything, mock.Anything).Return(quotaCore.QuotaCheckResult{Allowed: true}, nil).Maybe()
	mockQuotaSvc.EXPECT().CheckUploadQuota(mock.Anything, mock.Anything, mock.Anything).Return(quotaCore.QuotaCheckResult{Allowed: true}, nil).Maybe()
	mockQuotaSvc.EXPECT().CheckDownloadQuota(mock.Anything, mock.Anything, mock.Anything).Return(quotaCore.QuotaCheckResult{Allowed: true}, nil).Maybe()

	mockAdmin.EXPECT().Quota(mock.Anything, quotaKey).Return(accounts.Quota{
		Key:         quotaKey,
		Description: "test quota",
	}, nil).Maybe()

	expectedUserTargetBytes := internal.BandwidthBytesPerInterval(testBandwidthBytesPerSec)
	expectedFundTargetBytes := internal.CalculateFundTargetBytes(1, expectedUserTargetBytes)

	mockAdmin.EXPECT().PutQuota(mock.Anything, quotaKey, mock.MatchedBy(func(req accounts.PutQuotaRequest) bool {
		return req.FundTargetBytes != nil && *req.FundTargetBytes == expectedFundTargetBytes
	})).Return(nil).Once()

	coreTesting.RunTestCaseWithDB(t, func(tb coreTesting.TB, ctx coreTesting.TestContext) {
		account := &siaDB.SiaAccount{
			UserID:   userID,
			QuotaKey: quotaKey,
		}
		err := ctx.DB().Create(account).Error
		require.NoError(tb, err)

		// Create 2 app accounts for this sia account
		key1 := siaDB.DBAccountKeyFromPublicKey(types.GeneratePrivateKey().PublicKey())
		key2 := siaDB.DBAccountKeyFromPublicKey(types.GeneratePrivateKey().PublicKey())
		require.NoError(tb, ctx.DB().Create(&siaDB.SiaAppAccount{
			SiaAccountID: account.ID,
			AccountKey:   key1,
		}).Error)
		require.NoError(tb, ctx.DB().Create(&siaDB.SiaAppAccount{
			SiaAccountID: account.ID,
			AccountKey:   key2,
		}).Error)

		quotaSvc := core.GetService[pluginCore.QuotaService](ctx, pluginCore.QUOTA_SERVICE)
		quotaSvc.(*QuotaService).activeContractCount.Store(1)

		err = quotaSvc.EnforceFundingTarget(context.Background(), userID)
		assert.NoError(tb, err)
	}, opts)
}

// Regression: ConnectQuotaCheck always uses the single user bandwidth budget.
func TestConnectQuotaCheck_UsesSingleUserBudget(t *testing.T) {
	opts, _ := quotaTestOptionsWithMockAdminAndQuotaCore(t)

	userID := uint(1)
	connectKey := "test-key-zero-apps"

	coreTesting.RunTestCaseWithDB(t, func(tb coreTesting.TB, ctx coreTesting.TestContext) {
		account := &siaDB.SiaAccount{
			UserID:          userID,
			ConnectKey:      connectKey,
			FundTargetBytes: 1 << 30,
		}
		err := ctx.DB().Create(account).Error
		require.NoError(tb, err)

		expectedUploadBytes, expectedDownloadBytes := internal.PredictedBandwidthBytes(testBandwidthBytesPerSec)

		mockQS := core.GetService[*quotaCore.MockQuotaService](ctx, quotaCore.QUOTA_SERVICE)
		mockQS.EXPECT().GetConfigManager().Return(newTestConfigManager(userID, 120*1<<30)).Once()
		mockQS.EXPECT().CheckUploadQuota(mock.Anything, userID, expectedUploadBytes, mock.Anything).Return(quotaCore.QuotaCheckResult{
			Allowed: true,
		}, nil).Maybe()
		mockQS.EXPECT().CheckDownloadQuota(mock.Anything, userID, expectedDownloadBytes, mock.Anything).Return(quotaCore.QuotaCheckResult{
			Allowed: true,
		}, nil).Maybe()

		quotaSvc := core.GetService[pluginCore.QuotaService](ctx, pluginCore.QUOTA_SERVICE)
		result, err := quotaSvc.ConnectQuotaCheck(context.Background(), userID)

		require.NoError(tb, err)
		assert.True(tb, result.HasQuota)
	}, opts)
}

// Issue 3: when the plan's bandwidth budget exceeds the remaining quota, the
// target is clamped to the remaining bytes instead of being zeroed.
func TestEnforceFundingTarget_ClampsTargetToRemainingQuota(t *testing.T) {
	opts, mockAdmin, mockQuotaSvc := quotaTestOptionsWithMockAdminAndQuotaCoreHandle(t)

	userID := uint(700)
	quotaKey := "user-700"
	storageLimitBytes := uint64(10 * 1 << 30) // 10 GiB
	storageUsedBytes := uint64(4 * 1 << 30)   // 4 GiB
	window := quotaCore.LimitWindow{Type: quotaCore.WindowTypeCalendarDay}
	expectedUserTargetBytes := storageLimitBytes - storageUsedBytes // 6 GiB
	expectedFundTargetBytes := expectedUserTargetBytes / 3

	mockCM := &mockConfigManager{}
	mockCM.On("ResolveEffectiveLimits", mock.Anything, userID).Return(&quotaCore.EffectiveLimits{
		BandwidthBytesPerSec:  testBandwidthBytesPerSec,
		HasStorageLimitConfig: true,
		StorageLimitConfig: &quotaCore.Limit{
			Bytes:  storageLimitBytes,
			Window: window,
		},
	}, nil)

	mockUsage := quotaCore.NewMockUsageManager(t)
	mockUsage.EXPECT().GetUsageForWindow(mock.Anything, userID, quotaCore.UsageTypeStorageAdd, window).
		Return(storageUsedBytes, time.Now(), time.Now(), nil).Once()

	mockQuotaSvc.EXPECT().GetConfigManager().Return(mockCM).Maybe()
	mockQuotaSvc.EXPECT().GetUsageManager().Return(mockUsage).Once()
	mockQuotaSvc.EXPECT().CheckStorageQuota(mock.Anything, userID, expectedUserTargetBytes).Return(quotaCore.QuotaCheckResult{Allowed: true}, nil).Maybe()
	mockQuotaSvc.EXPECT().CheckUploadQuota(mock.Anything, userID, expectedUserTargetBytes).Return(quotaCore.QuotaCheckResult{Allowed: true}, nil).Maybe()
	mockQuotaSvc.EXPECT().CheckDownloadQuota(mock.Anything, userID, expectedUserTargetBytes).Return(quotaCore.QuotaCheckResult{Allowed: true}, nil).Maybe()

	mockAdmin.EXPECT().Quota(mock.Anything, quotaKey).Return(accounts.Quota{
		Key:         quotaKey,
		Description: "test quota",
	}, nil).Maybe()
	mockAdmin.EXPECT().PutQuota(mock.Anything, quotaKey, mock.MatchedBy(func(req accounts.PutQuotaRequest) bool {
		return req.FundTargetBytes != nil && *req.FundTargetBytes == expectedFundTargetBytes
	})).Return(nil).Once()

	coreTesting.RunTestCaseWithDB(t, func(tb coreTesting.TB, ctx coreTesting.TestContext) {
		account := &siaDB.SiaAccount{UserID: userID, QuotaKey: quotaKey}
		require.NoError(tb, ctx.DB().Create(account).Error)

		quotaSvc := core.GetService[pluginCore.QuotaService](ctx, pluginCore.QUOTA_SERVICE)
		quotaSvc.(*QuotaService).activeContractCount.Store(3)
		require.NoError(tb, quotaSvc.EnforceFundingTarget(context.Background(), userID))
	}, opts)
}

// Issue 3: the connect prediction is also clamped to remaining quota, so a
// plan smaller than one interval's bandwidth budget is still usable.
func TestConnectQuotaCheck_ClampsPredictionToRemainingQuota(t *testing.T) {
	opts, _ := quotaTestOptionsWithMockAdminAndQuotaCore(t)

	userID := uint(701)
	storageLimitBytes := uint64(10 * 1 << 30)
	storageUsedBytes := uint64(4 * 1 << 30)
	window := quotaCore.LimitWindow{Type: quotaCore.WindowTypeCalendarDay}
	expectedUserTargetBytes := storageLimitBytes - storageUsedBytes

	mockCM := &mockConfigManager{}
	mockCM.On("ResolveEffectiveLimits", mock.Anything, userID).Return(&quotaCore.EffectiveLimits{
		BandwidthBytesPerSec:  testBandwidthBytesPerSec,
		HasStorageLimitConfig: true,
		StorageLimitConfig: &quotaCore.Limit{
			Bytes:  storageLimitBytes,
			Window: window,
		},
	}, nil)

	mockUsage := quotaCore.NewMockUsageManager(t)
	mockUsage.EXPECT().GetUsageForWindow(mock.Anything, userID, quotaCore.UsageTypeStorageAdd, window).
		Return(storageUsedBytes, time.Now(), time.Now(), nil).Once()

	coreTesting.RunTestCaseWithDB(t, func(tb coreTesting.TB, ctx coreTesting.TestContext) {
		account := &siaDB.SiaAccount{UserID: userID, ConnectKey: "test-key-clamped", FundTargetBytes: 1 << 30}
		require.NoError(tb, ctx.DB().Create(account).Error)

		mockQS := core.GetService[*quotaCore.MockQuotaService](ctx, quotaCore.QUOTA_SERVICE)
		mockQS.EXPECT().GetConfigManager().Return(mockCM).Once()
		mockQS.EXPECT().GetUsageManager().Return(mockUsage).Once()
		mockQS.EXPECT().CheckUploadQuota(mock.Anything, userID, expectedUserTargetBytes, mock.Anything).Return(quotaCore.QuotaCheckResult{Allowed: true}, nil).Once()
		mockQS.EXPECT().CheckDownloadQuota(mock.Anything, userID, expectedUserTargetBytes, mock.Anything).Return(quotaCore.QuotaCheckResult{Allowed: true}, nil).Once()

		quotaSvc := core.GetService[pluginCore.QuotaService](ctx, pluginCore.QUOTA_SERVICE)
		result, err := quotaSvc.ConnectQuotaCheck(context.Background(), userID)
		require.NoError(tb, err)
		assert.True(tb, result.HasQuota)
	}, opts)
}

// A plan without a bandwidth rate fails closed.
func TestEnforceFundingTarget_ZeroBandwidthFailsClosed(t *testing.T) {
	opts, mockAdmin, mockQuotaSvc := quotaTestOptionsWithMockAdminAndQuotaCoreHandle(t)

	userID := uint(702)
	quotaKey := "user-702"

	mockCM := &mockConfigManager{}
	mockCM.On("ResolveEffectiveLimits", mock.Anything, userID).Return(&quotaCore.EffectiveLimits{
		HasStorageLimitConfig: true,
		StorageLimitConfig:    &quotaCore.Limit{Bytes: 10 * 1 << 30},
	}, nil)

	mockQuotaSvc.EXPECT().GetConfigManager().Return(mockCM).Maybe()
	mockAdmin.EXPECT().Quota(mock.Anything, quotaKey).Return(accounts.Quota{
		Key:             quotaKey,
		Description:     "test quota",
		FundTargetBytes: 1 << 30,
	}, nil).Maybe()
	mockAdmin.EXPECT().PutQuota(mock.Anything, quotaKey, mock.MatchedBy(func(req accounts.PutQuotaRequest) bool {
		return req.FundTargetBytes != nil && *req.FundTargetBytes == 0
	})).Return(nil).Once()

	coreTesting.RunTestCaseWithDB(t, func(tb coreTesting.TB, ctx coreTesting.TestContext) {
		account := &siaDB.SiaAccount{UserID: userID, QuotaKey: quotaKey, FundTargetBytes: 1 << 30}
		require.NoError(tb, ctx.DB().Create(account).Error)

		quotaSvc := core.GetService[pluginCore.QuotaService](ctx, pluginCore.QUOTA_SERVICE)
		quotaSvc.(*QuotaService).activeContractCount.Store(1)
		require.NoError(tb, quotaSvc.EnforceFundingTarget(context.Background(), userID))
	}, opts)
}

// No active contracts means there is nothing to fund; the target must be
// zeroed instead of leaving a stale value in indexd.
func TestEnforceFundingTarget_NoActiveContractsZeroesTarget(t *testing.T) {
	opts, mockAdmin, mockQuotaSvc := quotaTestOptionsWithMockAdminAndQuotaCoreHandle(t)

	userID := uint(703)
	quotaKey := "user-703"

	mockQuotaSvc.EXPECT().GetConfigManager().Return(newTestConfigManager(userID, 120*1<<30)).Once()
	mockAdmin.EXPECT().Quota(mock.Anything, quotaKey).Return(accounts.Quota{
		Key:             quotaKey,
		Description:     "test quota",
		FundTargetBytes: 1 << 30,
	}, nil).Maybe()
	mockAdmin.EXPECT().PutQuota(mock.Anything, quotaKey, mock.MatchedBy(func(req accounts.PutQuotaRequest) bool {
		return req.FundTargetBytes != nil && *req.FundTargetBytes == 0
	})).Return(nil).Once()

	coreTesting.RunTestCaseWithDB(t, func(tb coreTesting.TB, ctx coreTesting.TestContext) {
		account := &siaDB.SiaAccount{UserID: userID, QuotaKey: quotaKey, FundTargetBytes: 1 << 30}
		require.NoError(tb, ctx.DB().Create(account).Error)

		quotaSvc := core.GetService[pluginCore.QuotaService](ctx, pluginCore.QUOTA_SERVICE)
		require.NoError(tb, quotaSvc.EnforceFundingTarget(context.Background(), userID))
	}, opts)
}

// Existing accounts whose funding target is already correct must still have
// their legacy pinned-data limit clamped for the wasm SDK.
func TestEnforceFundingTarget_ClampsUnsafeLimitWhenTargetUnchanged(t *testing.T) {
	opts, mockAdmin, mockQuotaSvc := quotaTestOptionsWithMockAdminAndQuotaCoreHandle(t)

	userID := uint(705)
	quotaKey := "user-705"
	expectedFundTargetBytes := internal.CalculateFundTargetBytes(
		1, internal.BandwidthBytesPerInterval(testBandwidthBytesPerSec))

	mockQuotaSvc.EXPECT().GetConfigManager().
		Return(newTestConfigManager(userID, 120*1<<30)).Once()
	mockQuotaSvc.EXPECT().CheckStorageQuota(mock.Anything, mock.Anything, mock.Anything).
		Return(quotaCore.QuotaCheckResult{Allowed: true}, nil).Maybe()
	mockQuotaSvc.EXPECT().CheckUploadQuota(mock.Anything, mock.Anything, mock.Anything).
		Return(quotaCore.QuotaCheckResult{Allowed: true}, nil).Maybe()
	mockQuotaSvc.EXPECT().CheckDownloadQuota(mock.Anything, mock.Anything, mock.Anything).
		Return(quotaCore.QuotaCheckResult{Allowed: true}, nil).Maybe()

	mockAdmin.EXPECT().Quota(mock.Anything, quotaKey).Return(accounts.Quota{
		Key:             quotaKey,
		Description:     "test quota",
		FundTargetBytes: expectedFundTargetBytes,
		MaxPinnedData:   internal.MaxPinnedDataSafeForJS + 1,
	}, nil).Once()
	mockAdmin.EXPECT().PutQuota(mock.Anything, quotaKey, mock.MatchedBy(func(req accounts.PutQuotaRequest) bool {
		return req.FundTargetBytes != nil &&
			*req.FundTargetBytes == expectedFundTargetBytes &&
			req.MaxPinnedData == internal.MaxPinnedDataSafeForJS
	})).Return(nil).Once()

	coreTesting.RunTestCaseWithDB(t, func(tb coreTesting.TB, ctx coreTesting.TestContext) {
		account := &siaDB.SiaAccount{
			UserID:          userID,
			QuotaKey:        quotaKey,
			FundTargetBytes: expectedFundTargetBytes,
		}
		require.NoError(tb, ctx.DB().Create(account).Error)

		quotaSvc := core.GetService[pluginCore.QuotaService](ctx, pluginCore.QUOTA_SERVICE)
		quotaSvc.(*QuotaService).activeContractCount.Store(1)
		require.NoError(tb, quotaSvc.EnforceFundingTarget(context.Background(), userID))
	}, opts)
}

// If indexd already has the right target, reconcile the local row without
// rewriting the quota. ConnectQuotaCheck reads the local value.
func TestEnforceFundingTarget_ReconcilesLocalTargetWhenIndexdMatches(t *testing.T) {
	opts, mockAdmin, mockQuotaSvc := quotaTestOptionsWithMockAdminAndQuotaCoreHandle(t)

	userID := uint(706)
	quotaKey := "user-706"
	expectedFundTargetBytes := internal.CalculateFundTargetBytes(
		1, internal.BandwidthBytesPerInterval(testBandwidthBytesPerSec))

	mockQuotaSvc.EXPECT().GetConfigManager().
		Return(newTestConfigManager(userID, 120*1<<30)).Once()
	mockQuotaSvc.EXPECT().CheckStorageQuota(mock.Anything, mock.Anything, mock.Anything).
		Return(quotaCore.QuotaCheckResult{Allowed: true}, nil).Maybe()
	mockQuotaSvc.EXPECT().CheckUploadQuota(mock.Anything, mock.Anything, mock.Anything).
		Return(quotaCore.QuotaCheckResult{Allowed: true}, nil).Maybe()
	mockQuotaSvc.EXPECT().CheckDownloadQuota(mock.Anything, mock.Anything, mock.Anything).
		Return(quotaCore.QuotaCheckResult{Allowed: true}, nil).Maybe()

	mockAdmin.EXPECT().Quota(mock.Anything, quotaKey).Return(accounts.Quota{
		Key:             quotaKey,
		Description:     "test quota",
		FundTargetBytes: expectedFundTargetBytes,
		MaxPinnedData:   internal.MaxPinnedDataSafeForJS,
	}, nil).Once()

	coreTesting.RunTestCaseWithDB(t, func(tb coreTesting.TB, ctx coreTesting.TestContext) {
		account := &siaDB.SiaAccount{
			UserID:   userID,
			QuotaKey: quotaKey,
		}
		require.NoError(tb, ctx.DB().Create(account).Error)

		quotaSvc := core.GetService[pluginCore.QuotaService](ctx, pluginCore.QUOTA_SERVICE)
		quotaSvc.(*QuotaService).activeContractCount.Store(1)
		require.NoError(tb, quotaSvc.EnforceFundingTarget(context.Background(), userID))

		var got siaDB.SiaAccount
		require.NoError(tb, ctx.DB().First(&got, account.ID).Error)
		assert.Equal(tb, expectedFundTargetBytes, got.FundTargetBytes)
	}, opts)
}

// A transient usage-store error must skip the update so a paying user keeps
// their previous target instead of being zeroed.
func TestEnforceFundingTarget_UsageReadErrorSkipsUpdate(t *testing.T) {
	opts, _ := quotaTestOptionsWithMockAdminAndQuotaCore(t)

	userID := uint(704)
	quotaKey := "user-704"
	window := quotaCore.LimitWindow{Type: quotaCore.WindowTypeCalendarDay}

	mockCM := &mockConfigManager{}
	mockCM.On("ResolveEffectiveLimits", mock.Anything, userID).Return(&quotaCore.EffectiveLimits{
		BandwidthBytesPerSec:  testBandwidthBytesPerSec,
		HasStorageLimitConfig: true,
		StorageLimitConfig: &quotaCore.Limit{
			Bytes:  10 * 1 << 30,
			Window: window,
		},
	}, nil)

	mockUsage := quotaCore.NewMockUsageManager(t)
	mockUsage.EXPECT().GetUsageForWindow(mock.Anything, userID, quotaCore.UsageTypeStorageAdd, window).
		Return(uint64(0), time.Time{}, time.Time{}, errors.New("usage store unavailable")).Once()

	coreTesting.RunTestCaseWithDB(t, func(tb coreTesting.TB, ctx coreTesting.TestContext) {
		account := &siaDB.SiaAccount{UserID: userID, QuotaKey: quotaKey, FundTargetBytes: 1 << 30}
		require.NoError(tb, ctx.DB().Create(account).Error)

		mockQS := core.GetService[*quotaCore.MockQuotaService](ctx, quotaCore.QUOTA_SERVICE)
		mockQS.EXPECT().GetConfigManager().Return(mockCM).Once()
		mockQS.EXPECT().GetUsageManager().Return(mockUsage).Once()

		quotaSvc := core.GetService[pluginCore.QuotaService](ctx, pluginCore.QUOTA_SERVICE)
		err := quotaSvc.EnforceFundingTarget(context.Background(), userID)
		require.Error(tb, err)
		require.Contains(tb, err.Error(), "usage store unavailable")
	}, opts)
}

// Windowless limits are unbounded in the quota plugin, so they do not clamp
// the interval target. This matches GetWindowBytesRemaining's semantics.
func TestMinRemainingQuotaBytes_WindowlessLimitsAreUnbounded(t *testing.T) {
	limits := &quotaCore.EffectiveLimits{
		StorageLimitConfig:  &quotaCore.Limit{Bytes: 1 << 30},
		UploadLimitConfig:   &quotaCore.Limit{Bytes: 1 << 20},
		DownloadLimitConfig: &quotaCore.Limit{Bytes: 1 << 20},
	}

	remaining, err := minRemainingQuotaBytes(context.Background(), nil, 1, limits)
	require.NoError(t, err)
	assert.Equal(t, ^uint64(0), remaining)
}

// Regression: CalculateFundTargetBytes edge cases.
func TestCalculateFundTargetBytes_EdgeCases(t *testing.T) {
	expected := internal.BandwidthBytesPerInterval(testBandwidthBytesPerSec)

	// Zero contracts or zero target → 0
	assert.Equal(t, uint64(0), internal.CalculateFundTargetBytes(0, expected))
	assert.Equal(t, uint64(0), internal.CalculateFundTargetBytes(1, 0))
	// One contract → full user target
	assert.Equal(t, expected, internal.CalculateFundTargetBytes(1, expected))
	// Contracts split the same user target, they do not add to it
	assert.Equal(t, expected/2, internal.CalculateFundTargetBytes(2, expected))
	assert.Equal(t, expected/10, internal.CalculateFundTargetBytes(10, expected))
}

// Regression: PredictedBandwidthBytes is one user-wide budget per direction.
func TestPredictedBandwidthBytes_UsesSingleUserBudget(t *testing.T) {
	expected := internal.BandwidthBytesPerInterval(testBandwidthBytesPerSec)
	upload, download := internal.PredictedBandwidthBytes(testBandwidthBytesPerSec)
	assert.Equal(t, expected, upload)
	assert.Equal(t, expected, download)

	upload, download = internal.PredictedBandwidthBytes(0)
	assert.Equal(t, uint64(0), upload)
	assert.Equal(t, uint64(0), download)
}
