package sia

import (
	"bytes"
	"errors"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
	pluginCore "go.lumeweb.com/portal-plugin-sia/core"
	"go.lumeweb.com/portal-plugin-sia/internal"
	siaDB "go.lumeweb.com/portal-plugin-sia/internal/db"

	"go.lumeweb.com/portal/core"
	coreTesting "go.lumeweb.com/portal/core/testing"
	coreMocks "go.lumeweb.com/portal/core/testing/mocks"
	"go.lumeweb.com/portal/db/models"
	"go.lumeweb.com/portal/event"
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

// hashMatcher matches a pin/upload lookup for exactly the given hash.
func hashMatcher(want core.StorageHash) any {
	return mock.MatchedBy(func(h core.StorageHash) bool {
		return h != nil && bytes.Equal(h.Multihash(), want.Multihash())
	})
}

// objectDeleteFixture registers a user, an app account and one object.
type objectDeleteFixture struct {
	svc     *SiaService
	account *siaDB.SiaAccount
	app     *siaDB.SiaAppAccount
	pinSvc  *coreMocks.MockPinService
	upload  *coreMocks.MockUploadService
}

func newObjectDeleteFixture(tb coreTesting.TB, ctx coreTesting.TestContext, userID uint) *objectDeleteFixture {
	tb.Helper()
	svc := core.GetService[pluginCore.SiaService](ctx, pluginCore.SIA_SERVICE).(*SiaService)

	account, err := svc.RegisterAccount(ctx, userID)
	require.NoError(tb, err)

	app, err := svc.RegisterAppAccount(ctx, account.ID, generateTestPublicKey())
	require.NoError(tb, err)

	return &objectDeleteFixture{
		svc:     svc,
		account: account,
		app:     app,
		pinSvc:  core.GetService[*coreMocks.MockPinService](ctx, core.PIN_SERVICE),
		upload:  core.GetService[*coreMocks.MockUploadService](ctx, core.UPLOAD_SERVICE),
	}
}

// expectRelease installs the pin and upload expectations for releasing one
// slab's storage: one user pin, unpin event, and the upload delete.
func (f *objectDeleteFixture) expectRelease(tb coreTesting.TB, slabID string, pinID uint, size uint64) {
	tb.Helper()
	storageHash, err := internal.NewSiaHash(slabID)
	require.NoError(tb, err)

	f.pinSvc.EXPECT().GetAllPinsByHash(mock.Anything, hashMatcher(storageHash)).Return([]*models.Pin{
		{Model: gorm.Model{ID: pinID}, UserID: f.account.UserID, UploadID: pinID},
	}, nil).Once()
	f.pinSvc.EXPECT().DeletePin(mock.Anything, pinID).Return(nil).Once()
	f.upload.EXPECT().GetUploadByID(mock.Anything, pinID).Return(&models.Upload{
		Model: gorm.Model{ID: pinID}, UserID: f.account.UserID, Size: size,
	}, nil).Once()
	f.upload.EXPECT().DeleteUpload(mock.Anything, hashMatcher(storageHash)).Return(nil).Once()
}

// TestDeleteObjectAndReleaseSlabs_ReleasesLastRefSlabs: indexd unpins every
// slab the deleted object was the last reference to, so the mirror and the
// user's pins must follow instead of waiting for a prune.
func TestDeleteObjectAndReleaseSlabs_ReleasesLastRefSlabs(t *testing.T) {
	coreTesting.RunTestCaseWithDB(t, func(tb coreTesting.TB, ctx coreTesting.TestContext) {
		f := newObjectDeleteFixture(tb, ctx, 1)

		slab1, slab2 := generateSlabID(), generateSlabID()
		objectID := generateSlabID()
		require.NoError(tb, f.svc.RegisterSlab(ctx, f.app.ID, slab1))
		require.NoError(tb, f.svc.RegisterSlab(ctx, f.app.ID, slab2))
		require.NoError(tb, f.svc.RegisterObject(ctx, f.app.ID, objectID, []string{slab1, slab2}))

		f.expectRelease(tb, slab1, 31, 4096)
		f.expectRelease(tb, slab2, 32, 8192)

		var unpinned int
		core.Listen(ctx, event.EVENT_STORAGE_OBJECT_UNPINNED, func(e *core.CoreEvent[event.StorageObjectUnpinnedEvent]) error {
			unpinned++
			return nil
		})

		require.NoError(tb, f.svc.DeleteObjectAndReleaseSlabs(ctx, f.account.UserID, f.app.ID, objectID))

		f.pinSvc.AssertExpectations(tb)
		f.upload.AssertExpectations(tb)
		assert.Equal(tb, 2, unpinned, "both slab pins must release their storage usage")

		assert.Zero(tb, countLiveRows(tb, ctx, &siaDB.SiaSlab{}, "sia_app_account_id = ?", f.app.ID))
		assert.Zero(tb, countLiveRows(tb, ctx, &siaDB.SiaObject{}, "sia_app_account_id = ?", f.app.ID))
		assert.Zero(tb, countLiveRows(tb, ctx, &siaDB.SiaObjectSlab{}, "1 = 1"))
	}, TestOptions)
}

// TestDeleteObjectAndReleaseSlabs_KeepsSlabReferencedByAnotherObject: indexd
// keeps a slab pinned while another object of the same account still
// references it, so that slab must keep its row and pin.
func TestDeleteObjectAndReleaseSlabs_KeepsSlabReferencedByAnotherObject(t *testing.T) {
	coreTesting.RunTestCaseWithDB(t, func(tb coreTesting.TB, ctx coreTesting.TestContext) {
		f := newObjectDeleteFixture(tb, ctx, 1)

		shared, only := generateSlabID(), generateSlabID()
		objectID, otherObject := generateSlabID(), generateSlabID()
		for _, slabID := range []string{shared, only} {
			require.NoError(tb, f.svc.RegisterSlab(ctx, f.app.ID, slabID))
		}
		require.NoError(tb, f.svc.RegisterObject(ctx, f.app.ID, objectID, []string{shared, only}))
		require.NoError(tb, f.svc.RegisterObject(ctx, f.app.ID, otherObject, []string{shared}))

		f.expectRelease(tb, only, 41, 4096)

		sharedHash, err := internal.NewSiaHash(shared)
		require.NoError(tb, err)

		require.NoError(tb, f.svc.DeleteObjectAndReleaseSlabs(ctx, f.account.UserID, f.app.ID, objectID))

		f.pinSvc.AssertNotCalled(tb, "GetAllPinsByHash", mock.Anything, hashMatcher(sharedHash))
		f.pinSvc.AssertExpectations(tb)
		f.upload.AssertExpectations(tb)

		assert.Equal(tb, int64(1), countLiveRows(tb, ctx, &siaDB.SiaSlab{}, "sia_app_account_id = ? AND slab_id = ?", f.app.ID, shared))
		assert.Zero(tb, countLiveRows(tb, ctx, &siaDB.SiaSlab{}, "sia_app_account_id = ? AND slab_id = ?", f.app.ID, only))
	}, TestOptions)
}

// TestDeleteObjectAndReleaseSlabs_KeepsPinTrackedByOtherApp: an indexd pin
// belongs to an app key while a Portal pin belongs to the user, so another app
// of the same user tracking the slab keeps the user's pin and quota alive.
func TestDeleteObjectAndReleaseSlabs_KeepsPinTrackedByOtherApp(t *testing.T) {
	coreTesting.RunTestCaseWithDB(t, func(tb coreTesting.TB, ctx coreTesting.TestContext) {
		f := newObjectDeleteFixture(tb, ctx, 1)

		otherApp, err := f.svc.RegisterAppAccount(ctx, f.account.ID, generateTestPublicKey())
		require.NoError(tb, err)

		slabID := generateSlabID()
		objectID := generateSlabID()
		require.NoError(tb, f.svc.RegisterSlab(ctx, f.app.ID, slabID))
		require.NoError(tb, f.svc.RegisterSlab(ctx, otherApp.ID, slabID))
		require.NoError(tb, f.svc.RegisterObject(ctx, f.app.ID, objectID, []string{slabID}))

		slabHash, err := internal.NewSiaHash(slabID)
		require.NoError(tb, err)

		require.NoError(tb, f.svc.DeleteObjectAndReleaseSlabs(ctx, f.account.UserID, f.app.ID, objectID))

		f.pinSvc.AssertNotCalled(tb, "GetAllPinsByHash", mock.Anything, hashMatcher(slabHash))

		// This app's slab row is gone; the other app's row keeps tracking it.
		assert.Zero(tb, countLiveRows(tb, ctx, &siaDB.SiaSlab{}, "sia_app_account_id = ?", f.app.ID))
		assert.Equal(tb, int64(1), countLiveRows(tb, ctx, &siaDB.SiaSlab{}, "sia_app_account_id = ?", otherApp.ID))
	}, TestOptions)
}

// TestDeleteObjectAndReleaseSlabs_RePinAfterDelete: our mirror revives deleted
// rows, so deleting, re-pinning and deleting again must release twice instead
// of tripping over the tombstones.
func TestDeleteObjectAndReleaseSlabs_RePinAfterDelete(t *testing.T) {
	coreTesting.RunTestCaseWithDB(t, func(tb coreTesting.TB, ctx coreTesting.TestContext) {
		f := newObjectDeleteFixture(tb, ctx, 1)

		slabID := generateSlabID()
		objectID := generateSlabID()
		require.NoError(tb, f.svc.RegisterSlab(ctx, f.app.ID, slabID))
		require.NoError(tb, f.svc.RegisterObject(ctx, f.app.ID, objectID, []string{slabID}))

		f.expectRelease(tb, slabID, 51, 4096)
		require.NoError(tb, f.svc.DeleteObjectAndReleaseSlabs(ctx, f.account.UserID, f.app.ID, objectID))

		require.NoError(tb, f.svc.RegisterObject(ctx, f.app.ID, objectID, []string{slabID}))

		// The revived object must reference the revived slab: deleting it again
		// has to find the edge, not just the object row.
		assert.Equal(tb, int64(1), countLiveRows(tb, ctx, &siaDB.SiaSlab{}, "sia_app_account_id = ? AND slab_id = ?", f.app.ID, slabID))
		assert.Equal(tb, int64(1), countLiveRows(tb, ctx, &siaDB.SiaObjectSlab{}, "1 = 1"))

		f.expectRelease(tb, slabID, 52, 4096)
		require.NoError(tb, f.svc.DeleteObjectAndReleaseSlabs(ctx, f.account.UserID, f.app.ID, objectID))

		f.pinSvc.AssertExpectations(tb)
		f.upload.AssertExpectations(tb)
		assert.Zero(tb, countLiveRows(tb, ctx, &siaDB.SiaSlab{}, "sia_app_account_id = ?", f.app.ID))
	}, TestOptions)
}

// TestDeleteObjectAndReleaseSlabs_MissingObjectRow: indexd unpinned slabs for
// an object our mirror never saw. Guessing which slabs to retire could free
// data another object still references, so do nothing and stay quiet about it.
func TestDeleteObjectAndReleaseSlabs_MissingObjectRow(t *testing.T) {
	coreTesting.RunTestCaseWithDB(t, func(tb coreTesting.TB, ctx coreTesting.TestContext) {
		f := newObjectDeleteFixture(tb, ctx, 1)

		slabID := generateSlabID()
		require.NoError(tb, f.svc.RegisterSlab(ctx, f.app.ID, slabID))

		slabHash, err := internal.NewSiaHash(slabID)
		require.NoError(tb, err)

		require.NoError(tb, f.svc.DeleteObjectAndReleaseSlabs(ctx, f.account.UserID, f.app.ID, generateSlabID()))

		f.pinSvc.AssertNotCalled(tb, "GetAllPinsByHash", mock.Anything, hashMatcher(slabHash))
		assert.Equal(tb, int64(1), countLiveRows(tb, ctx, &siaDB.SiaSlab{}, "sia_app_account_id = ?", f.app.ID))

		// Repeating the delete is a no-op, not an error.
		require.NoError(tb, f.svc.DeleteObjectAndReleaseSlabs(ctx, f.account.UserID, f.app.ID, generateSlabID()))
	}, TestOptions)
}

// TestDeleteObjectAndReleaseSlabs_KeepsPinWhenRetireFails: if the slab cannot
// be retired the refcount is unknown, and unknown must not free usage.
func TestDeleteObjectAndReleaseSlabs_KeepsPinWhenRetireFails(t *testing.T) {
	coreTesting.RunTestCaseWithDB(t, func(tb coreTesting.TB, ctx coreTesting.TestContext) {
		f := newObjectDeleteFixture(tb, ctx, 1)

		slabID := generateSlabID()
		objectID := generateSlabID()
		require.NoError(tb, f.svc.RegisterSlab(ctx, f.app.ID, slabID))
		require.NoError(tb, f.svc.RegisterObject(ctx, f.app.ID, objectID, []string{slabID}))

		slabHash, err := internal.NewSiaHash(slabID)
		require.NoError(tb, err)

		// RetireSlab is not on an interface, so fail its write at the driver
		// level: giving up on the slab is the behaviour under test.
		callback := ctx.DB().Callback().Update()
		require.NoError(tb, callback.Before("gorm:update").Register("test_fail_slab_update", func(tx *gorm.DB) {
			if tx.Statement.Table == "sia_slabs" {
				tx.AddError(errors.New("injected slab write failure"))
			}
		}))
		tb.Cleanup(func() { _ = callback.Remove("test_fail_slab_update") })

		require.NoError(tb, f.svc.DeleteObjectAndReleaseSlabs(ctx, f.account.UserID, f.app.ID, objectID))

		f.pinSvc.AssertNotCalled(tb, "GetAllPinsByHash", mock.Anything, hashMatcher(slabHash))
		assert.Equal(tb, int64(1), countLiveRows(tb, ctx, &siaDB.SiaSlab{}, "sia_app_account_id = ? AND slab_id = ?", f.app.ID, slabID))
	}, TestOptions)
}
