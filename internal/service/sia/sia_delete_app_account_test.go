package sia

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
	pluginCore "go.lumeweb.com/portal-plugin-sia/core"
	"go.lumeweb.com/portal-plugin-sia/internal/db"
	siaMocks "go.lumeweb.com/portal-plugin-sia/internal/testing/mocks"
	"go.lumeweb.com/portal/core"
	coreTesting "go.lumeweb.com/portal/core/testing"
	coreMocks "go.lumeweb.com/portal/core/testing/mocks"
	"go.lumeweb.com/portal/db/models"
	"go.sia.tech/core/types"
	"gorm.io/gorm"
)

// TestDeleteAppAccount_NotFound verifies that DeleteAppAccount returns
// gorm.ErrRecordNotFound when the public key does not match any app account
// for the given Sia account. This exercises the DB lookup query directly
// against a real SQLite database, ensuring the query references valid tables
// and columns.
func TestDeleteAppAccount_NotFound(t *testing.T) {
	coreTesting.RunTestCaseWithDB(t, func(tb coreTesting.TB, ctx coreTesting.TestContext) {
		siaSvc := core.GetService[pluginCore.SiaService](ctx, pluginCore.SIA_SERVICE)

		account, err := siaSvc.RegisterAccount(ctx, 1)
		require.NoError(tb, err)

		pk := generateTestPublicKey()

		_, err = siaSvc.RegisterAppAccount(ctx, account.ID, pk)
		require.NoError(tb, err)

		// Look up a different key that was never registered
		otherKey := generateTestPublicKey()

		err = siaSvc.DeleteAppAccount(ctx, account.ID, otherKey)
		require.Error(tb, err)
		assert.ErrorIs(tb, err, gorm.ErrRecordNotFound)
	}, TestOptions)
}

// TestDeleteAppAccount_DBLookupSucceeds verifies that DeleteAppAccount finds
// the app account by its public key and proceeds past the DB lookup stage.
// Without an admin client configured (as in tests), the method returns an
// "admin client not configured" error — but this confirms the query executed
// successfully against the correct schema.
func TestDeleteAppAccount_DBLookupSucceeds(t *testing.T) {
	coreTesting.RunTestCaseWithDB(t, func(tb coreTesting.TB, ctx coreTesting.TestContext) {
		siaSvc := core.GetService[pluginCore.SiaService](ctx, pluginCore.SIA_SERVICE)

		account, err := siaSvc.RegisterAccount(ctx, 1)
		require.NoError(tb, err)

		pk := generateTestPublicKey()

		_, err = siaSvc.RegisterAppAccount(ctx, account.ID, pk)
		require.NoError(tb, err)

		err = siaSvc.DeleteAppAccount(ctx, account.ID, pk)
		require.Error(tb, err)
		assert.Contains(tb, err.Error(), "admin client")
	}, TestOptions)
}

// helper: build a service with a scripted admin client and register an app.
func setupDeletableApp(tb coreTesting.TB, ctx coreTesting.TestContext, userID uint, pk types.PublicKey) (*SiaService, *db.SiaAppAccount) {
	svc := core.GetService[pluginCore.SiaService](ctx, pluginCore.SIA_SERVICE).(*SiaService)

	adminClient := siaMocks.NewMockAdminClient(tb)
	adminClient.EXPECT().DeleteAccount(mock.Anything, mock.Anything).Return(nil).Once()
	svc.adminClient = adminClient

	account, err := svc.RegisterAccount(ctx, userID)
	require.NoError(tb, err)

	appAccount, err := svc.RegisterAppAccount(ctx, account.ID, pk)
	require.NoError(tb, err)

	return svc, appAccount
}

func countLiveRows(tb coreTesting.TB, ctx coreTesting.TestContext, model any, query string, args ...any) int64 {
	var count int64
	require.NoError(tb, ctx.DB().Model(model).Where(query, args...).Count(&count).Error)
	return count
}

// TestDeleteAppAccount_ReleasesPinWhenLastApp covers the aftermath of deleting
// an app account: indexd soft deletes the account and later drops everything
// only that account pinned, so the user's pin, upload and quota must be
// released rather than left pointing at data nobody stores.
func TestDeleteAppAccount_ReleasesPinWhenLastApp(t *testing.T) {
	coreTesting.RunTestCaseWithDB(t, func(tb coreTesting.TB, ctx coreTesting.TestContext) {
		pk := generateTestPublicKey()
		siaSvc, appAccount := setupDeletableApp(tb, ctx, 1, pk)

		slabID := generateSlabID()
		require.NoError(tb, siaSvc.RegisterSlab(ctx, appAccount.ID, slabID))
		require.NoError(tb, siaSvc.RegisterObject(ctx, appAccount.ID, "obj1", []string{slabID}))

		mockPinSvc := core.GetService[*coreMocks.MockPinService](ctx, core.PIN_SERVICE)
		mockUploadSvc := core.GetService[*coreMocks.MockUploadService](ctx, core.UPLOAD_SERVICE)

		mockPinSvc.EXPECT().GetAllPinsByHash(mock.Anything, storageHashMatcher()).Return([]*models.Pin{
			{Model: gorm.Model{ID: 7}, UserID: 1, UploadID: 1},
		}, nil).Once()
		mockPinSvc.EXPECT().DeletePin(mock.Anything, uint(7)).Return(nil).Once()
		mockUploadSvc.EXPECT().DeleteUpload(mock.Anything, storageHashMatcher()).Return(nil).Once()

		require.NoError(tb, siaSvc.DeleteAppAccount(ctx, appAccount.SiaAccountID, pk))

		mockPinSvc.AssertExpectations(tb)
		mockUploadSvc.AssertExpectations(tb)

		// The deleted app's local records must not survive as live rows; they
		// would keep the slab looking referenced and block future releases.
		assert.Equal(tb, int64(0), countLiveRows(tb, ctx, &db.SiaSlab{}, "sia_app_account_id = ?", appAccount.ID))
		assert.Equal(tb, int64(0), countLiveRows(tb, ctx, &db.SiaObject{}, "sia_app_account_id = ?", appAccount.ID))
	}, TestOptions)
}

// TestDeleteAppAccount_KeepsPinWhenOtherAppTracksSlab is the guard: indexd keeps
// a slab pinned while another account references it, so the same user's other
// app still needs the pin, the upload and the quota usage.
func TestDeleteAppAccount_KeepsPinWhenOtherAppTracksSlab(t *testing.T) {
	coreTesting.RunTestCaseWithDB(t, func(tb coreTesting.TB, ctx coreTesting.TestContext) {
		pk := generateTestPublicKey()
		siaSvc, appAccount := setupDeletableApp(tb, ctx, 1, pk)

		otherApp, err := siaSvc.RegisterAppAccount(ctx, appAccount.SiaAccountID, generateTestPublicKey())
		require.NoError(tb, err)

		slabID := generateSlabID()
		require.NoError(tb, siaSvc.RegisterSlab(ctx, appAccount.ID, slabID))
		require.NoError(tb, siaSvc.RegisterSlab(ctx, otherApp.ID, slabID))

		mockPinSvc := core.GetService[*coreMocks.MockPinService](ctx, core.PIN_SERVICE)
		mockUploadSvc := core.GetService[*coreMocks.MockUploadService](ctx, core.UPLOAD_SERVICE)

		require.NoError(tb, siaSvc.DeleteAppAccount(ctx, appAccount.SiaAccountID, pk))

		mockPinSvc.AssertNotCalled(tb, "DeletePin", mock.Anything, mock.Anything)
		mockUploadSvc.AssertNotCalled(tb, "DeleteUpload", mock.Anything, mock.Anything)

		assert.Equal(tb, int64(0), countLiveRows(tb, ctx, &db.SiaSlab{}, "sia_app_account_id = ?", appAccount.ID))
		assert.Equal(tb, int64(1), countLiveRows(tb, ctx, &db.SiaSlab{}, "sia_app_account_id = ?", otherApp.ID))
	}, TestOptions)
}

// TestDeleteAppAccount_KeepsUploadForOtherUserPins checks the upload refcount:
// the deleted user's pin goes, but an upload that another user still pins must
// stay, otherwise their download and usage records break.
func TestDeleteAppAccount_KeepsUploadForOtherUserPins(t *testing.T) {
	coreTesting.RunTestCaseWithDB(t, func(tb coreTesting.TB, ctx coreTesting.TestContext) {
		pk := generateTestPublicKey()
		siaSvc, appAccount := setupDeletableApp(tb, ctx, 1, pk)

		slabID := generateSlabID()
		require.NoError(tb, siaSvc.RegisterSlab(ctx, appAccount.ID, slabID))

		mockPinSvc := core.GetService[*coreMocks.MockPinService](ctx, core.PIN_SERVICE)
		mockUploadSvc := core.GetService[*coreMocks.MockUploadService](ctx, core.UPLOAD_SERVICE)

		mockPinSvc.EXPECT().GetAllPinsByHash(mock.Anything, storageHashMatcher()).Return([]*models.Pin{
			{Model: gorm.Model{ID: 7}, UserID: 1, UploadID: 1},
			{Model: gorm.Model{ID: 9}, UserID: 2, UploadID: 2},
		}, nil).Once()
		mockPinSvc.EXPECT().DeletePin(mock.Anything, uint(7)).Return(nil).Once()

		require.NoError(tb, siaSvc.DeleteAppAccount(ctx, appAccount.SiaAccountID, pk))

		mockPinSvc.AssertNotCalled(tb, "DeletePin", mock.Anything, uint(9))
		mockUploadSvc.AssertNotCalled(tb, "DeleteUpload", mock.Anything, mock.Anything)
	}, TestOptions)
}
