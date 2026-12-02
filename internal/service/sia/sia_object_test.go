package sia

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
	pluginCore "go.lumeweb.com/portal-plugin-sia/core"
	siaDB "go.lumeweb.com/portal-plugin-sia/internal/db"
	"go.lumeweb.com/portal/core"
	coreTesting "go.lumeweb.com/portal/core/testing"
	coreMocks "go.lumeweb.com/portal/core/testing/mocks"
	"go.lumeweb.com/portal/db/models"
	"go.sia.tech/core/types"
	"gorm.io/gorm"
)

func generateTestPublicKey() types.PublicKey {
	return types.GeneratePrivateKey().PublicKey()
}

// backdateSlab ages a local slab record so prune timelines can be tested
// without sleeping. indexd uses slabs.pinned_at for the same purpose.
func backdateSlab(tb coreTesting.TB, ctx coreTesting.TestContext, slabID string, age time.Duration) {
	tb.Helper()
	require.NoError(tb, ctx.DB().Model(&siaDB.SiaSlab{}).
		Where("slab_id = ?", slabID).
		UpdateColumn("updated_at", time.Now().Add(-age)).Error)
}

func TestRegisterObject_Success(t *testing.T) {
	coreTesting.RunTestCaseWithDB(t, func(tb coreTesting.TB, ctx coreTesting.TestContext) {
		siaSvc := core.GetService[pluginCore.SiaService](ctx, pluginCore.SIA_SERVICE)

		account, err := siaSvc.RegisterAccount(ctx, 1)
		require.NoError(tb, err)

		appAccount, err := siaSvc.RegisterAppAccount(ctx, account.ID, generateTestPublicKey())
		require.NoError(tb, err)

		slab1 := generateSlabID()
		slab2 := generateSlabID()
		err = siaSvc.RegisterSlab(ctx, appAccount.ID, slab1)
		require.NoError(tb, err)
		err = siaSvc.RegisterSlab(ctx, appAccount.ID, slab2)
		require.NoError(tb, err)

		err = siaSvc.RegisterObject(ctx, appAccount.ID, "obj1", []string{slab1, slab2})
		require.NoError(tb, err)
	}, TestOptions)
}

func TestRegisterObject_Idempotent(t *testing.T) {
	coreTesting.RunTestCaseWithDB(t, func(tb coreTesting.TB, ctx coreTesting.TestContext) {
		siaSvc := core.GetService[pluginCore.SiaService](ctx, pluginCore.SIA_SERVICE)

		account, err := siaSvc.RegisterAccount(ctx, 1)
		require.NoError(tb, err)

		appAccount, err := siaSvc.RegisterAppAccount(ctx, account.ID, generateTestPublicKey())
		require.NoError(tb, err)

		slab1 := generateSlabID()
		err = siaSvc.RegisterSlab(ctx, appAccount.ID, slab1)
		require.NoError(tb, err)

		err = siaSvc.RegisterObject(ctx, appAccount.ID, "obj1", []string{slab1})
		require.NoError(tb, err)

		err = siaSvc.RegisterObject(ctx, appAccount.ID, "obj1", []string{slab1})
		require.NoError(tb, err)
	}, TestOptions)
}

// TestRegisterObject_RevivesDeletedObject: DeleteObject soft deletes the object
// and its edges, so pinning the same object again must revive those rows. The
// composite keys are unique, so a plain insert would collide with the tombstone
// and leave the object without its slab edges.
func TestRegisterObject_RevivesDeletedObject(t *testing.T) {
	coreTesting.RunTestCaseWithDB(t, func(tb coreTesting.TB, ctx coreTesting.TestContext) {
		siaSvc := core.GetService[pluginCore.SiaService](ctx, pluginCore.SIA_SERVICE)

		account, err := siaSvc.RegisterAccount(ctx, 1)
		require.NoError(tb, err)

		appAccount, err := siaSvc.RegisterAppAccount(ctx, account.ID, generateTestPublicKey())
		require.NoError(tb, err)

		slab1 := generateSlabID()
		require.NoError(tb, siaSvc.RegisterSlab(ctx, appAccount.ID, slab1))
		require.NoError(tb, siaSvc.RegisterObject(ctx, appAccount.ID, "obj1", []string{slab1}))
		require.NoError(tb, siaSvc.DeleteObject(ctx, appAccount.ID, "obj1"))

		liveObjects := func() int64 {
			var count int64
			require.NoError(tb, ctx.DB().Model(&siaDB.SiaObject{}).
				Where("sia_app_account_id = ? AND object_id = ?", appAccount.ID, "obj1").
				Count(&count).Error)
			return count
		}
		liveEdges := func() int64 {
			var count int64
			require.NoError(tb, ctx.DB().Model(&siaDB.SiaObjectSlab{}).
				Where("deleted_at IS NULL").
				Count(&count).Error)
			return count
		}

		require.Zero(tb, liveObjects())
		require.Zero(tb, liveEdges())

		require.NoError(tb, siaSvc.RegisterObject(ctx, appAccount.ID, "obj1", []string{slab1}))

		assert.Equal(tb, int64(1), liveObjects(), "the deleted object row must come back")
		assert.Equal(tb, int64(1), liveEdges(), "the object must get its slab edge back")

		orphaned, err := siaSvc.FindOrphanedSlabs(ctx, appAccount.ID)
		require.NoError(tb, err)
		assert.Empty(tb, orphaned)
	}, TestOptions)
}

// TestRegisterObject_RepairsUnknownSlab: indexd accepted an object that
// references a slab, so the app does pin that slab and the mirror is simply
// behind. Dropping the edge would later let an unpin free data this object
// still uses, so the missing slab row is repaired instead.
func TestRegisterObject_RepairsUnknownSlab(t *testing.T) {
	coreTesting.RunTestCaseWithDB(t, func(tb coreTesting.TB, ctx coreTesting.TestContext) {
		siaSvc := core.GetService[pluginCore.SiaService](ctx, pluginCore.SIA_SERVICE)

		account, err := siaSvc.RegisterAccount(ctx, 1)
		require.NoError(tb, err)

		appAccount, err := siaSvc.RegisterAppAccount(ctx, account.ID, generateTestPublicKey())
		require.NoError(tb, err)

		slab1 := generateSlabID()
		require.NoError(tb, siaSvc.RegisterSlab(ctx, appAccount.ID, slab1))

		// The app pinned this slab, but the mirror lost the row.
		missingSlab := generateSlabID()

		require.NoError(tb, siaSvc.RegisterObject(ctx, appAccount.ID, "obj1", []string{slab1, missingSlab}))

		slabs, err := siaSvc.ListSlabsByAppAccount(ctx, appAccount.ID)
		require.NoError(tb, err)
		assert.Len(tb, slabs, 2)

		// Both edges exist, so neither slab looks orphaned.
		orphaned, err := siaSvc.FindOrphanedSlabs(ctx, appAccount.ID)
		require.NoError(tb, err)
		assert.Empty(tb, orphaned)

		// And the edge is real: dropping the object orphans both slabs.
		require.NoError(tb, siaSvc.DeleteObject(ctx, appAccount.ID, "obj1"))
		orphaned, err = siaSvc.FindOrphanedSlabs(ctx, appAccount.ID)
		require.NoError(tb, err)
		assert.ElementsMatch(tb, []string{slab1, missingSlab}, orphaned)
	}, TestOptions)
}

func TestDeleteObject_Success(t *testing.T) {
	coreTesting.RunTestCaseWithDB(t, func(tb coreTesting.TB, ctx coreTesting.TestContext) {
		siaSvc := core.GetService[pluginCore.SiaService](ctx, pluginCore.SIA_SERVICE)

		account, err := siaSvc.RegisterAccount(ctx, 1)
		require.NoError(tb, err)

		appAccount, err := siaSvc.RegisterAppAccount(ctx, account.ID, generateTestPublicKey())
		require.NoError(tb, err)

		slab1 := generateSlabID()
		err = siaSvc.RegisterSlab(ctx, appAccount.ID, slab1)
		require.NoError(tb, err)

		err = siaSvc.RegisterObject(ctx, appAccount.ID, "obj1", []string{slab1})
		require.NoError(tb, err)

		err = siaSvc.DeleteObject(ctx, appAccount.ID, "obj1")
		require.NoError(tb, err)

		orphaned, err := siaSvc.FindOrphanedSlabs(ctx, appAccount.ID)
		require.NoError(tb, err)
		assert.Contains(tb, orphaned, slab1)
	}, TestOptions)
}

func TestDeleteObject_NotFound(t *testing.T) {
	coreTesting.RunTestCaseWithDB(t, func(tb coreTesting.TB, ctx coreTesting.TestContext) {
		siaSvc := core.GetService[pluginCore.SiaService](ctx, pluginCore.SIA_SERVICE)

		account, err := siaSvc.RegisterAccount(ctx, 1)
		require.NoError(tb, err)

		appAccount, err := siaSvc.RegisterAppAccount(ctx, account.ID, generateTestPublicKey())
		require.NoError(tb, err)

		err = siaSvc.DeleteObject(ctx, appAccount.ID, "nonexistent")
		require.NoError(tb, err)
	}, TestOptions)
}

func TestDeleteObject_OnlyDeletesTarget(t *testing.T) {
	coreTesting.RunTestCaseWithDB(t, func(tb coreTesting.TB, ctx coreTesting.TestContext) {
		siaSvc := core.GetService[pluginCore.SiaService](ctx, pluginCore.SIA_SERVICE)

		account, err := siaSvc.RegisterAccount(ctx, 1)
		require.NoError(tb, err)

		appAccount, err := siaSvc.RegisterAppAccount(ctx, account.ID, generateTestPublicKey())
		require.NoError(tb, err)

		slab1 := generateSlabID()
		slab2 := generateSlabID()
		err = siaSvc.RegisterSlab(ctx, appAccount.ID, slab1)
		require.NoError(tb, err)
		err = siaSvc.RegisterSlab(ctx, appAccount.ID, slab2)
		require.NoError(tb, err)

		err = siaSvc.RegisterObject(ctx, appAccount.ID, "obj1", []string{slab1})
		require.NoError(tb, err)
		err = siaSvc.RegisterObject(ctx, appAccount.ID, "obj2", []string{slab2})
		require.NoError(tb, err)

		err = siaSvc.DeleteObject(ctx, appAccount.ID, "obj1")
		require.NoError(tb, err)

		orphaned, err := siaSvc.FindOrphanedSlabs(ctx, appAccount.ID)
		require.NoError(tb, err)
		assert.Contains(tb, orphaned, slab1)
		assert.NotContains(tb, orphaned, slab2)
	}, TestOptions)
}

func TestFindOrphanedSlabs_None(t *testing.T) {
	coreTesting.RunTestCaseWithDB(t, func(tb coreTesting.TB, ctx coreTesting.TestContext) {
		siaSvc := core.GetService[pluginCore.SiaService](ctx, pluginCore.SIA_SERVICE)

		account, err := siaSvc.RegisterAccount(ctx, 1)
		require.NoError(tb, err)

		appAccount, err := siaSvc.RegisterAppAccount(ctx, account.ID, generateTestPublicKey())
		require.NoError(tb, err)

		slab1 := generateSlabID()
		err = siaSvc.RegisterSlab(ctx, appAccount.ID, slab1)
		require.NoError(tb, err)
		err = siaSvc.RegisterObject(ctx, appAccount.ID, "obj1", []string{slab1})
		require.NoError(tb, err)

		orphaned, err := siaSvc.FindOrphanedSlabs(ctx, appAccount.ID)
		require.NoError(tb, err)
		assert.Len(tb, orphaned, 0)
	}, TestOptions)
}

func TestFindOrphanedSlabs_AfterObjectDeleted(t *testing.T) {
	coreTesting.RunTestCaseWithDB(t, func(tb coreTesting.TB, ctx coreTesting.TestContext) {
		siaSvc := core.GetService[pluginCore.SiaService](ctx, pluginCore.SIA_SERVICE)

		account, err := siaSvc.RegisterAccount(ctx, 1)
		require.NoError(tb, err)

		appAccount, err := siaSvc.RegisterAppAccount(ctx, account.ID, generateTestPublicKey())
		require.NoError(tb, err)

		slab1 := generateSlabID()
		err = siaSvc.RegisterSlab(ctx, appAccount.ID, slab1)
		require.NoError(tb, err)
		err = siaSvc.RegisterObject(ctx, appAccount.ID, "obj1", []string{slab1})
		require.NoError(tb, err)

		err = siaSvc.DeleteObject(ctx, appAccount.ID, "obj1")
		require.NoError(tb, err)

		orphaned, err := siaSvc.FindOrphanedSlabs(ctx, appAccount.ID)
		require.NoError(tb, err)
		assert.Contains(tb, orphaned, slab1)
	}, TestOptions)
}

func TestFindOrphanedSlabs_SharedSlabNotOrphanedIfOtherObjectRefs(t *testing.T) {
	coreTesting.RunTestCaseWithDB(t, func(tb coreTesting.TB, ctx coreTesting.TestContext) {
		siaSvc := core.GetService[pluginCore.SiaService](ctx, pluginCore.SIA_SERVICE)

		account, err := siaSvc.RegisterAccount(ctx, 1)
		require.NoError(tb, err)

		appAccount, err := siaSvc.RegisterAppAccount(ctx, account.ID, generateTestPublicKey())
		require.NoError(tb, err)

		slab1 := generateSlabID()
		err = siaSvc.RegisterSlab(ctx, appAccount.ID, slab1)
		require.NoError(tb, err)

		err = siaSvc.RegisterObject(ctx, appAccount.ID, "obj1", []string{slab1})
		require.NoError(tb, err)
		err = siaSvc.RegisterObject(ctx, appAccount.ID, "obj2", []string{slab1})
		require.NoError(tb, err)

		err = siaSvc.DeleteObject(ctx, appAccount.ID, "obj1")
		require.NoError(tb, err)

		orphaned, err := siaSvc.FindOrphanedSlabs(ctx, appAccount.ID)
		require.NoError(tb, err)
		assert.NotContains(tb, orphaned, slab1)
	}, TestOptions)
}

// TestPruneSlabs_KeepsObjectReferences prunes after an object was registered:
// the object graph must survive. indexd never deletes objects and only unpins
// slabs no object references, so neither may local prune.
func TestPruneSlabs_KeepsObjectReferences(t *testing.T) {
	coreTesting.RunTestCaseWithDB(t, func(tb coreTesting.TB, ctx coreTesting.TestContext) {
		siaSvc := core.GetService[pluginCore.SiaService](ctx, pluginCore.SIA_SERVICE)

		account, err := siaSvc.RegisterAccount(ctx, 1)
		require.NoError(tb, err)

		appAccount, err := siaSvc.RegisterAppAccount(ctx, account.ID, generateTestPublicKey())
		require.NoError(tb, err)

		slab1 := generateSlabID()
		require.NoError(tb, siaSvc.RegisterSlab(ctx, appAccount.ID, slab1))
		require.NoError(tb, siaSvc.RegisterObject(ctx, appAccount.ID, "obj1", []string{slab1}))

		mockPinSvc := core.GetService[*coreMocks.MockPinService](ctx, core.PIN_SERVICE)
		mockUploadSvc := core.GetService[*coreMocks.MockUploadService](ctx, core.UPLOAD_SERVICE)
		mockPinSvc.EXPECT().GetAllPinsByHash(mock.Anything, mock.Anything).Return([]*models.Pin{}, nil).Maybe()
		mockUploadSvc.EXPECT().DeleteUpload(mock.Anything, mock.Anything).Return(nil).Maybe()

		require.NoError(tb, siaSvc.PruneSlabs(ctx, appAccount.ID))

		orphaned, err := siaSvc.FindOrphanedSlabs(ctx, appAccount.ID)
		require.NoError(tb, err)
		assert.Empty(tb, orphaned, "objects must survive a prune, so their slabs are not orphans")

		slabs, err := siaSvc.ListSlabsByAppAccount(ctx, appAccount.ID)
		require.NoError(tb, err)
		assert.Len(tb, slabs, 1)

		mockPinSvc.AssertNotCalled(tb, "GetAllPinsByHash", mock.Anything, mock.Anything)
		mockUploadSvc.AssertNotCalled(tb, "DeleteUpload", mock.Anything, mock.Anything)
	}, TestOptions)
}

// TestPruneSlabs_DefaultWindowKeepsYoungSlabs covers indexd's age window: a
// slab pinned within the last 72h is not eligible for pruning, referenced or
// not, so local prune must leave a young orphan alone.
func TestPruneSlabs_DefaultWindowKeepsYoungSlabs(t *testing.T) {
	coreTesting.RunTestCaseWithDB(t, func(tb coreTesting.TB, ctx coreTesting.TestContext) {
		siaSvc := core.GetService[pluginCore.SiaService](ctx, pluginCore.SIA_SERVICE)

		account, err := siaSvc.RegisterAccount(ctx, 1)
		require.NoError(tb, err)

		appAccount, err := siaSvc.RegisterAppAccount(ctx, account.ID, generateTestPublicKey())
		require.NoError(tb, err)

		slab1 := generateSlabID()
		require.NoError(tb, siaSvc.RegisterSlab(ctx, appAccount.ID, slab1))

		mockPinSvc := core.GetService[*coreMocks.MockPinService](ctx, core.PIN_SERVICE)
		mockUploadSvc := core.GetService[*coreMocks.MockUploadService](ctx, core.UPLOAD_SERVICE)
		mockPinSvc.EXPECT().GetAllPinsByHash(mock.Anything, mock.Anything).Return([]*models.Pin{}, nil).Maybe()
		mockUploadSvc.EXPECT().DeleteUpload(mock.Anything, mock.Anything).Return(nil).Maybe()

		require.NoError(tb, siaSvc.PruneSlabs(ctx, appAccount.ID))

		slabs, err := siaSvc.ListSlabsByAppAccount(ctx, appAccount.ID)
		require.NoError(tb, err)
		assert.Len(tb, slabs, 1, "a slab inside indexd's prune window must survive")

		mockPinSvc.AssertNotCalled(tb, "GetAllPinsByHash", mock.Anything, mock.Anything)
		mockUploadSvc.AssertNotCalled(tb, "DeleteUpload", mock.Anything, mock.Anything)
	}, TestOptions)
}

func TestPruneSlabsBefore_OldOrphan_DeletesPinAndUpload(t *testing.T) {
	coreTesting.RunTestCaseWithDB(t, func(tb coreTesting.TB, ctx coreTesting.TestContext) {
		siaSvc := core.GetService[pluginCore.SiaService](ctx, pluginCore.SIA_SERVICE)

		account, err := siaSvc.RegisterAccount(ctx, 1)
		require.NoError(tb, err)

		appAccount, err := siaSvc.RegisterAppAccount(ctx, account.ID, generateTestPublicKey())
		require.NoError(tb, err)

		slab1 := generateSlabID()
		require.NoError(tb, siaSvc.RegisterSlab(ctx, appAccount.ID, slab1))
		require.NoError(tb, siaSvc.RegisterObject(ctx, appAccount.ID, "obj1", []string{slab1}))
		require.NoError(tb, siaSvc.DeleteObject(ctx, appAccount.ID, "obj1"))
		backdateSlab(tb, ctx, slab1, 100*time.Hour)

		mockPinSvc := core.GetService[*coreMocks.MockPinService](ctx, core.PIN_SERVICE)
		mockUploadSvc := core.GetService[*coreMocks.MockUploadService](ctx, core.UPLOAD_SERVICE)

		mockPinSvc.EXPECT().GetAllPinsByHash(mock.Anything, storageHashMatcher()).Return([]*models.Pin{
			{Model: gorm.Model{ID: 1}, UserID: 1, UploadID: 1},
		}, nil).Once()
		mockPinSvc.EXPECT().DeletePin(mock.Anything, uint(1)).Return(nil).Once()
		mockUploadSvc.EXPECT().DeleteUpload(mock.Anything, storageHashMatcher()).Return(nil).Once()

		require.NoError(tb, siaSvc.PruneSlabsBefore(ctx, appAccount.ID, time.Now()))

		slabs, err := siaSvc.ListSlabsByAppAccount(ctx, appAccount.ID)
		require.NoError(tb, err)
		assert.Empty(tb, slabs)
	}, TestOptions)
}

// TestPruneSlabsBefore_ZeroCutoffStaysZero: a caller-supplied zero cutoff must
// not be widened to indexd's default window, or the mirror prunes slabs indexd
// kept.
func TestPruneSlabsBefore_ZeroCutoffStaysZero(t *testing.T) {
	coreTesting.RunTestCaseWithDB(t, func(tb coreTesting.TB, ctx coreTesting.TestContext) {
		siaSvc := core.GetService[pluginCore.SiaService](ctx, pluginCore.SIA_SERVICE)

		account, err := siaSvc.RegisterAccount(ctx, 1)
		require.NoError(tb, err)

		appAccount, err := siaSvc.RegisterAppAccount(ctx, account.ID, generateTestPublicKey())
		require.NoError(tb, err)

		slabID := generateSlabID()
		require.NoError(tb, siaSvc.RegisterSlab(ctx, appAccount.ID, slabID))
		backdateSlab(tb, ctx, slabID, 100*time.Hour)

		mockPinSvc := core.GetService[*coreMocks.MockPinService](ctx, core.PIN_SERVICE)

		require.NoError(tb, siaSvc.PruneSlabsBefore(ctx, appAccount.ID, time.Time{}))

		slabs, err := siaSvc.ListSlabsByAppAccount(ctx, appAccount.ID)
		require.NoError(tb, err)
		assert.Len(tb, slabs, 1)
		mockPinSvc.AssertNotCalled(tb, "DeletePin", mock.Anything, mock.Anything)
	}, TestOptions)
}

// TestDeletePrunableSlab_AppliesPredicate checks the delete enforces the same
// predicate as the scan, so a slab re-pinned or referenced after the scan is
// not pruned from a stale snapshot.
func TestDeletePrunableSlab_AppliesPredicate(t *testing.T) {
	coreTesting.RunTestCaseWithDB(t, func(tb coreTesting.TB, ctx coreTesting.TestContext) {
		siaSvc := core.GetService[*SiaService](ctx, pluginCore.SIA_SERVICE)

		account, err := siaSvc.RegisterAccount(ctx, 1)
		require.NoError(tb, err)

		appAccount, err := siaSvc.RegisterAppAccount(ctx, account.ID, generateTestPublicKey())
		require.NoError(tb, err)

		cutoff := time.Now().Add(-72 * time.Hour)

		youngSlab := generateSlabID()
		require.NoError(tb, siaSvc.RegisterSlab(ctx, appAccount.ID, youngSlab))

		oldSlab := generateSlabID()
		require.NoError(tb, siaSvc.RegisterSlab(ctx, appAccount.ID, oldSlab))
		backdateSlab(tb, ctx, oldSlab, 100*time.Hour)

		referencedSlab := generateSlabID()
		require.NoError(tb, siaSvc.RegisterSlab(ctx, appAccount.ID, referencedSlab))
		require.NoError(tb, siaSvc.RegisterObject(ctx, appAccount.ID, "obj1", []string{referencedSlab}))
		backdateSlab(tb, ctx, referencedSlab, 100*time.Hour)

		deleted, err := siaSvc.deletePrunableSlab(ctx, appAccount.ID, youngSlab, cutoff)
		require.NoError(tb, err)
		assert.False(tb, deleted, "a young slab is not prunable")

		deleted, err = siaSvc.deletePrunableSlab(ctx, appAccount.ID, referencedSlab, cutoff)
		require.NoError(tb, err)
		assert.False(tb, deleted, "a referenced slab is not prunable")

		deleted, err = siaSvc.deletePrunableSlab(ctx, appAccount.ID, oldSlab, cutoff)
		require.NoError(tb, err)
		assert.True(tb, deleted, "an old unreferenced slab is prunable")
	}, TestOptions)
}

func TestPruneSlabsBefore_KeepsReferencedOldSlab(t *testing.T) {
	coreTesting.RunTestCaseWithDB(t, func(tb coreTesting.TB, ctx coreTesting.TestContext) {
		siaSvc := core.GetService[pluginCore.SiaService](ctx, pluginCore.SIA_SERVICE)

		account, err := siaSvc.RegisterAccount(ctx, 1)
		require.NoError(tb, err)

		appAccount, err := siaSvc.RegisterAppAccount(ctx, account.ID, generateTestPublicKey())
		require.NoError(tb, err)

		slab1 := generateSlabID()
		require.NoError(tb, siaSvc.RegisterSlab(ctx, appAccount.ID, slab1))
		require.NoError(tb, siaSvc.RegisterObject(ctx, appAccount.ID, "obj1", []string{slab1}))
		backdateSlab(tb, ctx, slab1, 100*time.Hour)

		mockPinSvc := core.GetService[*coreMocks.MockPinService](ctx, core.PIN_SERVICE)
		mockUploadSvc := core.GetService[*coreMocks.MockUploadService](ctx, core.UPLOAD_SERVICE)
		mockPinSvc.EXPECT().GetAllPinsByHash(mock.Anything, mock.Anything).Return([]*models.Pin{}, nil).Maybe()
		mockUploadSvc.EXPECT().DeleteUpload(mock.Anything, mock.Anything).Return(nil).Maybe()

		require.NoError(tb, siaSvc.PruneSlabsBefore(ctx, appAccount.ID, time.Now()))

		slabs, err := siaSvc.ListSlabsByAppAccount(ctx, appAccount.ID)
		require.NoError(tb, err)
		assert.Len(tb, slabs, 1, "a referenced slab is never prunable, however old it is")

		mockPinSvc.AssertNotCalled(tb, "GetAllPinsByHash", mock.Anything, mock.Anything)
		mockUploadSvc.AssertNotCalled(tb, "DeleteUpload", mock.Anything, mock.Anything)
	}, TestOptions)
}

func TestPruneSlabs_RePinRefreshesSlabAge(t *testing.T) {
	coreTesting.RunTestCaseWithDB(t, func(tb coreTesting.TB, ctx coreTesting.TestContext) {
		siaSvc := core.GetService[pluginCore.SiaService](ctx, pluginCore.SIA_SERVICE)

		account, err := siaSvc.RegisterAccount(ctx, 1)
		require.NoError(tb, err)

		appAccount, err := siaSvc.RegisterAppAccount(ctx, account.ID, generateTestPublicKey())
		require.NoError(tb, err)

		slab1 := generateSlabID()
		require.NoError(tb, siaSvc.RegisterSlab(ctx, appAccount.ID, slab1))
		backdateSlab(tb, ctx, slab1, 100*time.Hour)

		// A re-pin bumps indexd's pinned_at, so it must refresh local age too.
		require.NoError(tb, siaSvc.RegisterSlab(ctx, appAccount.ID, slab1))

		mockPinSvc := core.GetService[*coreMocks.MockPinService](ctx, core.PIN_SERVICE)
		mockUploadSvc := core.GetService[*coreMocks.MockUploadService](ctx, core.UPLOAD_SERVICE)
		mockPinSvc.EXPECT().GetAllPinsByHash(mock.Anything, mock.Anything).Return([]*models.Pin{}, nil).Maybe()
		mockUploadSvc.EXPECT().DeleteUpload(mock.Anything, mock.Anything).Return(nil).Maybe()

		require.NoError(tb, siaSvc.PruneSlabs(ctx, appAccount.ID))

		slabs, err := siaSvc.ListSlabsByAppAccount(ctx, appAccount.ID)
		require.NoError(tb, err)
		assert.Len(tb, slabs, 1, "a re-pinned slab is young again")

		mockPinSvc.AssertNotCalled(tb, "GetAllPinsByHash", mock.Anything, mock.Anything)
	}, TestOptions)
}

func TestPruneSlabs_ReRegisterAfterPruneRevivesSlab(t *testing.T) {
	coreTesting.RunTestCaseWithDB(t, func(tb coreTesting.TB, ctx coreTesting.TestContext) {
		siaSvc := core.GetService[pluginCore.SiaService](ctx, pluginCore.SIA_SERVICE)

		account, err := siaSvc.RegisterAccount(ctx, 1)
		require.NoError(tb, err)

		appAccount, err := siaSvc.RegisterAppAccount(ctx, account.ID, generateTestPublicKey())
		require.NoError(tb, err)

		slab1 := generateSlabID()
		require.NoError(tb, siaSvc.RegisterSlab(ctx, appAccount.ID, slab1))
		backdateSlab(tb, ctx, slab1, 100*time.Hour)

		mockPinSvc := core.GetService[*coreMocks.MockPinService](ctx, core.PIN_SERVICE)
		mockUploadSvc := core.GetService[*coreMocks.MockUploadService](ctx, core.UPLOAD_SERVICE)
		mockPinSvc.EXPECT().GetAllPinsByHash(mock.Anything, mock.Anything).Return([]*models.Pin{}, nil).Once()
		mockUploadSvc.EXPECT().DeleteUpload(mock.Anything, mock.Anything).Return(nil).Once()

		require.NoError(tb, siaSvc.PruneSlabsBefore(ctx, appAccount.ID, time.Now()))

		slabs, err := siaSvc.ListSlabsByAppAccount(ctx, appAccount.ID)
		require.NoError(tb, err)
		require.Empty(tb, slabs)

		// The app pins the same slab again: the soft-deleted row must come back,
		// otherwise its objects lose the slab link on the next prune.
		require.NoError(tb, siaSvc.RegisterSlab(ctx, appAccount.ID, slab1))
		require.NoError(tb, siaSvc.RegisterObject(ctx, appAccount.ID, "obj1", []string{slab1}))

		slabs, err = siaSvc.ListSlabsByAppAccount(ctx, appAccount.ID)
		require.NoError(tb, err)
		assert.Len(tb, slabs, 1)

		orphaned, err := siaSvc.FindOrphanedSlabs(ctx, appAccount.ID)
		require.NoError(tb, err)
		assert.Empty(tb, orphaned)
	}, TestOptions)
}

// TestPruneSlabs_SharedSlabKeepsPinsForOtherAccount: indexd only unlinks the
// pruning account's slab association when another account still references the
// slab, so drop that association but never the shared pins.
func TestPruneSlabs_SharedSlabKeepsPinsForOtherAccount(t *testing.T) {
	coreTesting.RunTestCaseWithDB(t, func(tb coreTesting.TB, ctx coreTesting.TestContext) {
		siaSvc := core.GetService[pluginCore.SiaService](ctx, pluginCore.SIA_SERVICE)

		account, err := siaSvc.RegisterAccount(ctx, 1)
		require.NoError(tb, err)

		appAccount1, err := siaSvc.RegisterAppAccount(ctx, account.ID, generateTestPublicKey())
		require.NoError(tb, err)
		appAccount2, err := siaSvc.RegisterAppAccount(ctx, account.ID, generateTestPublicKey())
		require.NoError(tb, err)

		slab1 := generateSlabID()
		require.NoError(tb, siaSvc.RegisterSlab(ctx, appAccount1.ID, slab1))
		require.NoError(tb, siaSvc.RegisterSlab(ctx, appAccount2.ID, slab1))
		require.NoError(tb, siaSvc.RegisterObject(ctx, appAccount2.ID, "obj2", []string{slab1}))
		backdateSlab(tb, ctx, slab1, 100*time.Hour)

		mockPinSvc := core.GetService[*coreMocks.MockPinService](ctx, core.PIN_SERVICE)
		mockUploadSvc := core.GetService[*coreMocks.MockUploadService](ctx, core.UPLOAD_SERVICE)
		mockPinSvc.EXPECT().GetAllPinsByHash(mock.Anything, mock.Anything).Return([]*models.Pin{}, nil).Maybe()
		mockUploadSvc.EXPECT().DeleteUpload(mock.Anything, mock.Anything).Return(nil).Maybe()

		require.NoError(tb, siaSvc.PruneSlabsBefore(ctx, appAccount1.ID, time.Now()))

		slabs1, err := siaSvc.ListSlabsByAppAccount(ctx, appAccount1.ID)
		require.NoError(tb, err)
		slabs2, err := siaSvc.ListSlabsByAppAccount(ctx, appAccount2.ID)
		require.NoError(tb, err)
		assert.Empty(tb, slabs1, "account 1's unpinned association is dropped")
		assert.Len(tb, slabs2, 1, "account 2 still tracks the slab")

		mockPinSvc.AssertNotCalled(tb, "GetAllPinsByHash", mock.Anything, mock.Anything)
		mockUploadSvc.AssertNotCalled(tb, "DeleteUpload", mock.Anything, mock.Anything)
	}, TestOptions)
}
