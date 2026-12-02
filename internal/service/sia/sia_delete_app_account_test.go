package sia

import (
	"bytes"
	"errors"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
	pluginCore "go.lumeweb.com/portal-plugin-sia/core"
	"go.lumeweb.com/portal-plugin-sia/internal"
	"go.lumeweb.com/portal-plugin-sia/internal/db"
	siaMocks "go.lumeweb.com/portal-plugin-sia/internal/testing/mocks"
	"go.lumeweb.com/portal/core"
	coreTesting "go.lumeweb.com/portal/core/testing"
	coreMocks "go.lumeweb.com/portal/core/testing/mocks"
	"go.lumeweb.com/portal/db/models"
	"go.lumeweb.com/portal/event"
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
		mockUploadSvc.EXPECT().GetUploadByID(mock.Anything, uint(1)).Return(&models.Upload{
			Model: gorm.Model{ID: 1}, UserID: 1, Size: 4096,
		}, nil).Once()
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

// TestDeleteAppAccount_ReleasesObjectPinWhenLastApp: object pins are virtual
// per-user rows created by the object handler, so the deleted app's objects
// must not leave ghost pins and uploads behind.
func TestDeleteAppAccount_ReleasesObjectPinWhenLastApp(t *testing.T) {
	coreTesting.RunTestCaseWithDB(t, func(tb coreTesting.TB, ctx coreTesting.TestContext) {
		pk := generateTestPublicKey()
		siaSvc, appAccount := setupDeletableApp(tb, ctx, 1, pk)

		// The app pinned an object; its slabs are tracked separately.
		objectID := generateSlabID()
		require.NoError(tb, siaSvc.RegisterObject(ctx, appAccount.ID, objectID, nil))

		objectHash, err := internal.NewSiaHash(objectID)
		require.NoError(tb, err)
		matchesObject := mock.MatchedBy(func(h core.StorageHash) bool {
			return h != nil && bytes.Equal(h.Multihash(), objectHash.Multihash())
		})

		mockPinSvc := core.GetService[*coreMocks.MockPinService](ctx, core.PIN_SERVICE)
		mockUploadSvc := core.GetService[*coreMocks.MockUploadService](ctx, core.UPLOAD_SERVICE)

		mockPinSvc.EXPECT().GetAllPinsByHash(mock.Anything, matchesObject).Return([]*models.Pin{
			{Model: gorm.Model{ID: 11}, UserID: 1, UploadID: 11},
		}, nil).Once()
		mockPinSvc.EXPECT().DeletePin(mock.Anything, uint(11)).Return(nil).Once()
		mockUploadSvc.EXPECT().GetUploadByID(mock.Anything, uint(11)).Return(&models.Upload{
			Model: gorm.Model{ID: 11}, UserID: 1, Size: 0,
		}, nil).Once()
		mockUploadSvc.EXPECT().DeleteUpload(mock.Anything, matchesObject).Return(nil).Once()

		var unpinned int
		core.Listen(ctx, event.EVENT_STORAGE_OBJECT_UNPINNED, func(e *core.CoreEvent[event.StorageObjectUnpinnedEvent]) error {
			unpinned++
			return nil
		})

		require.NoError(tb, siaSvc.DeleteAppAccount(ctx, appAccount.SiaAccountID, pk))

		assert.Zero(tb, unpinned, "a virtual object pin has no storage usage to release")

		mockPinSvc.AssertExpectations(tb)
		mockUploadSvc.AssertExpectations(tb)
	}, TestOptions)
}

// TestDeleteAppAccount_ChunksObjectLookupKeepsSharedPins covers a large app:
// the shared-object lookup is chunked to stay under the SQL bind limit, and
// batching must not change which pins survive.
func TestDeleteAppAccount_ChunksObjectLookupKeepsSharedPins(t *testing.T) {
	coreTesting.RunTestCaseWithDB(t, func(tb coreTesting.TB, ctx coreTesting.TestContext) {
		pk := generateTestPublicKey()
		siaSvc, appAccount := setupDeletableApp(tb, ctx, 1, pk)

		otherApp, err := siaSvc.RegisterAppAccount(ctx, appAccount.SiaAccountID, generateTestPublicKey())
		require.NoError(tb, err)

		// Five objects, one of them also tracked by another app of the user.
		objectIDs := make([]string, 5)
		for i := range objectIDs {
			objectIDs[i] = generateSlabID()
			require.NoError(tb, siaSvc.RegisterObject(ctx, appAccount.ID, objectIDs[i], nil))
		}
		sharedObject := objectIDs[2]
		require.NoError(tb, siaSvc.RegisterObject(ctx, otherApp.ID, sharedObject, nil))

		// Shrink the chunk so the test exercises multiple lookups.
		previousChunk := objectLookupChunk
		objectLookupChunk = 2
		tb.Cleanup(func() { objectLookupChunk = previousChunk })

		mockPinSvc := core.GetService[*coreMocks.MockPinService](ctx, core.PIN_SERVICE)
		mockUploadSvc := core.GetService[*coreMocks.MockUploadService](ctx, core.UPLOAD_SERVICE)

		for i, objectID := range objectIDs {
			if objectID == sharedObject {
				continue
			}
			storageHash, err := internal.NewSiaHash(objectID)
			require.NoError(tb, err)
			expectedHash := storageHash

			mockPinSvc.EXPECT().GetAllPinsByHash(mock.Anything, mock.MatchedBy(func(h core.StorageHash) bool {
				return h != nil && bytes.Equal(h.Multihash(), expectedHash.Multihash())
			})).Return([]*models.Pin{
				{Model: gorm.Model{ID: uint(20 + i)}, UserID: 1, UploadID: uint(20 + i)},
			}, nil).Once()
			mockPinSvc.EXPECT().DeletePin(mock.Anything, uint(20+i)).Return(nil).Once()
			mockUploadSvc.EXPECT().GetUploadByID(mock.Anything, uint(20+i)).Return(&models.Upload{
				Model: gorm.Model{ID: uint(20 + i)}, UserID: 1, Size: 0,
			}, nil).Once()
			mockUploadSvc.EXPECT().DeleteUpload(mock.Anything, mock.MatchedBy(func(h core.StorageHash) bool {
				return h != nil && bytes.Equal(h.Multihash(), expectedHash.Multihash())
			})).Return(nil).Once()
		}

		sharedHash, err := internal.NewSiaHash(sharedObject)
		require.NoError(tb, err)

		require.NoError(tb, siaSvc.DeleteAppAccount(ctx, appAccount.SiaAccountID, pk))

		mockPinSvc.AssertNotCalled(tb, "GetAllPinsByHash", mock.Anything, mock.MatchedBy(func(h core.StorageHash) bool {
			return h != nil && bytes.Equal(h.Multihash(), sharedHash.Multihash())
		}))
		mockPinSvc.AssertExpectations(tb)
		mockUploadSvc.AssertExpectations(tb)
	}, TestOptions)
}

// TestDeleteAppAccount_ChunksSlabLookupKeepsSharedSlabs covers a large app:
// the slab lookup is chunked like the object one, and batching must not change
// which pins survive.
func TestDeleteAppAccount_ChunksSlabLookupKeepsSharedSlabs(t *testing.T) {
	coreTesting.RunTestCaseWithDB(t, func(tb coreTesting.TB, ctx coreTesting.TestContext) {
		pk := generateTestPublicKey()
		siaSvc, appAccount := setupDeletableApp(tb, ctx, 1, pk)

		otherApp, err := siaSvc.RegisterAppAccount(ctx, appAccount.SiaAccountID, generateTestPublicKey())
		require.NoError(tb, err)

		slabIDs := make([]string, 5)
		for i := range slabIDs {
			slabIDs[i] = generateSlabID()
			require.NoError(tb, siaSvc.RegisterSlab(ctx, appAccount.ID, slabIDs[i]))
		}
		sharedSlab := slabIDs[3]
		require.NoError(tb, siaSvc.RegisterSlab(ctx, otherApp.ID, sharedSlab))

		previousChunk := objectLookupChunk
		objectLookupChunk = 2
		tb.Cleanup(func() { objectLookupChunk = previousChunk })

		mockPinSvc := core.GetService[*coreMocks.MockPinService](ctx, core.PIN_SERVICE)
		mockUploadSvc := core.GetService[*coreMocks.MockUploadService](ctx, core.UPLOAD_SERVICE)

		for i, slabID := range slabIDs {
			if slabID == sharedSlab {
				continue
			}
			slabHash, err := internal.NewSiaHash(slabID)
			require.NoError(tb, err)
			expectedHash := slabHash

			matches := mock.MatchedBy(func(h core.StorageHash) bool {
				return h != nil && bytes.Equal(h.Multihash(), expectedHash.Multihash())
			})

			mockPinSvc.EXPECT().GetAllPinsByHash(mock.Anything, matches).Return([]*models.Pin{
				{Model: gorm.Model{ID: uint(40 + i)}, UserID: 1, UploadID: uint(40 + i)},
			}, nil).Once()
			mockPinSvc.EXPECT().DeletePin(mock.Anything, uint(40+i)).Return(nil).Once()
			mockUploadSvc.EXPECT().GetUploadByID(mock.Anything, uint(40+i)).Return(&models.Upload{
				Model: gorm.Model{ID: uint(40 + i)}, UserID: 1, Size: 4096,
			}, nil).Once()
			mockUploadSvc.EXPECT().DeleteUpload(mock.Anything, matches).Return(nil).Once()
		}

		sharedHash, err := internal.NewSiaHash(sharedSlab)
		require.NoError(tb, err)

		require.NoError(tb, siaSvc.DeleteAppAccount(ctx, appAccount.SiaAccountID, pk))

		mockPinSvc.AssertNotCalled(tb, "GetAllPinsByHash", mock.Anything, mock.MatchedBy(func(h core.StorageHash) bool {
			return h != nil && bytes.Equal(h.Multihash(), sharedHash.Multihash())
		}))
		mockPinSvc.AssertExpectations(tb)
		mockUploadSvc.AssertExpectations(tb)
	}, TestOptions)
}

// TestDeleteAppAccount_SecondDeletionReleasesSharedPin: the release decision is
// made after this app's own rows are gone, so when two apps of the user share
// a slab and an object, the deletion that happens last releases the pin.
func TestDeleteAppAccount_SecondDeletionReleasesSharedPin(t *testing.T) {
	coreTesting.RunTestCaseWithDB(t, func(tb coreTesting.TB, ctx coreTesting.TestContext) {
		pkA := generateTestPublicKey()
		siaSvc, appA := setupDeletableApp(tb, ctx, 1, pkA)

		pkB := generateTestPublicKey()
		appB, err := siaSvc.RegisterAppAccount(ctx, appA.SiaAccountID, pkB)
		require.NoError(tb, err)

		slabID := generateSlabID()
		objectID := generateSlabID()
		for _, app := range []*db.SiaAppAccount{appA, appB} {
			require.NoError(tb, siaSvc.RegisterSlab(ctx, app.ID, slabID))
			require.NoError(tb, siaSvc.RegisterObject(ctx, app.ID, objectID, []string{slabID}))
		}

		// setupDeletableApp installed a single DeleteAccount expectation; this
		// test deletes two apps.
		siaSvc.adminClient.(*siaMocks.MockAdminClient).
			EXPECT().DeleteAccount(mock.Anything, mock.Anything).Return(nil).Once()

		mockPinSvc := core.GetService[*coreMocks.MockPinService](ctx, core.PIN_SERVICE)
		mockUploadSvc := core.GetService[*coreMocks.MockUploadService](ctx, core.UPLOAD_SERVICE)

		slabHash, err := internal.NewSiaHash(slabID)
		require.NoError(tb, err)
		objectHash, err := internal.NewSiaHash(objectID)
		require.NoError(tb, err)

		matches := func(want core.StorageHash) any {
			return mock.MatchedBy(func(h core.StorageHash) bool {
				return h != nil && bytes.Equal(h.Multihash(), want.Multihash())
			})
		}

		// The first app to go leaves the shared slab and object pinned.
		require.NoError(tb, siaSvc.DeleteAppAccount(ctx, appA.SiaAccountID, pkA))

		mockPinSvc.AssertNotCalled(tb, "GetAllPinsByHash", mock.Anything, matches(slabHash))
		mockPinSvc.AssertNotCalled(tb, "GetAllPinsByHash", mock.Anything, matches(objectHash))

		// The last app's deletion releases both, once each.
		mockPinSvc.EXPECT().GetAllPinsByHash(mock.Anything, matches(slabHash)).Return([]*models.Pin{
			{Model: gorm.Model{ID: 31}, UserID: 1, UploadID: 31},
		}, nil).Once()
		mockPinSvc.EXPECT().DeletePin(mock.Anything, uint(31)).Return(nil).Once()
		mockUploadSvc.EXPECT().GetUploadByID(mock.Anything, uint(31)).Return(&models.Upload{
			Model: gorm.Model{ID: 31}, UserID: 1, Size: 4096,
		}, nil).Once()
		mockUploadSvc.EXPECT().DeleteUpload(mock.Anything, matches(slabHash)).Return(nil).Once()

		mockPinSvc.EXPECT().GetAllPinsByHash(mock.Anything, matches(objectHash)).Return([]*models.Pin{
			{Model: gorm.Model{ID: 32}, UserID: 1, UploadID: 32},
		}, nil).Once()
		mockPinSvc.EXPECT().DeletePin(mock.Anything, uint(32)).Return(nil).Once()
		mockUploadSvc.EXPECT().GetUploadByID(mock.Anything, uint(32)).Return(&models.Upload{
			Model: gorm.Model{ID: 32}, UserID: 1, Size: 0,
		}, nil).Once()
		mockUploadSvc.EXPECT().DeleteUpload(mock.Anything, matches(objectHash)).Return(nil).Once()

		require.NoError(tb, siaSvc.DeleteAppAccount(ctx, appA.SiaAccountID, pkB))

		mockPinSvc.AssertExpectations(tb)
		mockUploadSvc.AssertExpectations(tb)
	}, TestOptions)
}

// TestReleaseUserPinAndUpload_KeepsUploadWhenPinDeleteFails: a pin that could
// not be deleted still references the upload, so removing the upload would
// break the record that pin points at.
func TestReleaseUserPinAndUpload_KeepsUploadWhenPinDeleteFails(t *testing.T) {
	coreTesting.RunTestCaseWithDB(t, func(tb coreTesting.TB, ctx coreTesting.TestContext) {
		siaSvc := core.GetService[*SiaService](ctx, pluginCore.SIA_SERVICE)

		slabID := generateSlabID()
		storageHash, err := internal.NewSiaHash(slabID)
		require.NoError(tb, err)

		mockPinSvc := core.GetService[*coreMocks.MockPinService](ctx, core.PIN_SERVICE)
		mockUploadSvc := core.GetService[*coreMocks.MockUploadService](ctx, core.UPLOAD_SERVICE)

		mockPinSvc.EXPECT().GetAllPinsByHash(mock.Anything, storageHashMatcher()).Return([]*models.Pin{
			{Model: gorm.Model{ID: 5}, UserID: 1, UploadID: 5},
		}, nil).Once()
		mockPinSvc.EXPECT().DeletePin(mock.Anything, uint(5)).Return(errors.New("db down")).Once()

		siaSvc.releaseUserPinAndUpload(ctx, 1, storageHash, slabID)

		mockUploadSvc.AssertNotCalled(tb, "DeleteUpload", mock.Anything, mock.Anything)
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
		mockUploadSvc.EXPECT().GetUploadByID(mock.Anything, uint(1)).Return(&models.Upload{
			Model: gorm.Model{ID: 1}, UserID: 1, Size: 4096,
		}, nil).Once()

		require.NoError(tb, siaSvc.DeleteAppAccount(ctx, appAccount.SiaAccountID, pk))

		mockPinSvc.AssertNotCalled(tb, "DeletePin", mock.Anything, uint(9))
		mockUploadSvc.AssertNotCalled(tb, "DeleteUpload", mock.Anything, mock.Anything)
	}, TestOptions)
}
