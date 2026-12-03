package sia

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	pluginCore "go.lumeweb.com/portal-plugin-sia/core"
	"go.lumeweb.com/portal/core"
	coreTesting "go.lumeweb.com/portal/core/testing"
)

func TestRegisterSlab_Success(t *testing.T) {
	coreTesting.RunTestCaseWithDB(t, func(tb coreTesting.TB, ctx coreTesting.TestContext) {
		siaSvc := core.GetService[pluginCore.SiaService](ctx, pluginCore.SIA_SERVICE)

		account, err := siaSvc.RegisterAccount(ctx, 1)
		require.NoError(tb, err)

		appAccount, err := siaSvc.RegisterAppAccount(ctx, account.ID, generateTestPublicKey())
		require.NoError(tb, err)

		err = siaSvc.RegisterSlab(ctx, appAccount.ID, "abc123def456")
		require.NoError(tb, err)

		slabs, err := siaSvc.ListSlabsByAppAccount(ctx, appAccount.ID)
		require.NoError(tb, err)
		assert.Len(tb, slabs, 1)
		assert.Equal(tb, "abc123def456", slabs[0].SlabID)
		assert.Equal(tb, appAccount.ID, slabs[0].SiaAppAccountID)
	}, TestOptions)
}

func TestRegisterSlab_Idempotent(t *testing.T) {
	coreTesting.RunTestCaseWithDB(t, func(tb coreTesting.TB, ctx coreTesting.TestContext) {
		siaSvc := core.GetService[pluginCore.SiaService](ctx, pluginCore.SIA_SERVICE)

		account, err := siaSvc.RegisterAccount(ctx, 1)
		require.NoError(tb, err)

		appAccount, err := siaSvc.RegisterAppAccount(ctx, account.ID, generateTestPublicKey())
		require.NoError(tb, err)

		err = siaSvc.RegisterSlab(ctx, appAccount.ID, "abc123def456")
		require.NoError(tb, err)

		err = siaSvc.RegisterSlab(ctx, appAccount.ID, "abc123def456")
		require.NoError(tb, err)

		slabs, err := siaSvc.ListSlabsByAppAccount(ctx, appAccount.ID)
		require.NoError(tb, err)
		assert.Len(tb, slabs, 1)
	}, TestOptions)
}

func TestRegisterSlab_RevivesAfterDelete(t *testing.T) {
	coreTesting.RunTestCaseWithDB(t, func(tb coreTesting.TB, ctx coreTesting.TestContext) {
		siaSvc := core.GetService[pluginCore.SiaService](ctx, pluginCore.SIA_SERVICE)

		account, err := siaSvc.RegisterAccount(ctx, 1)
		require.NoError(tb, err)

		appAccount, err := siaSvc.RegisterAppAccount(ctx, account.ID, generateTestPublicKey())
		require.NoError(tb, err)

		slabID := generateSlabID()
		require.NoError(tb, siaSvc.RegisterSlab(ctx, appAccount.ID, slabID))
		require.NoError(tb, siaSvc.DeleteSlab(ctx, appAccount.ID, slabID))

		// Slab rows are soft deleted, so a plain insert would collide with the
		// deleted row and silently leave the slab untracked. A re-pin after an
		// unpin has to revive the row: otherwise its objects can never be
		// linked again, and later unpins cannot tell that this app still has
		// the data.
		require.NoError(tb, siaSvc.RegisterSlab(ctx, appAccount.ID, slabID))

		slabs, err := siaSvc.ListSlabsByAppAccount(ctx, appAccount.ID)
		require.NoError(tb, err)
		assert.Len(tb, slabs, 1)
	}, TestOptions)
}

func TestRegisterSlab_DifferentSlabs(t *testing.T) {
	coreTesting.RunTestCaseWithDB(t, func(tb coreTesting.TB, ctx coreTesting.TestContext) {
		siaSvc := core.GetService[pluginCore.SiaService](ctx, pluginCore.SIA_SERVICE)

		account, err := siaSvc.RegisterAccount(ctx, 1)
		require.NoError(tb, err)

		appAccount, err := siaSvc.RegisterAppAccount(ctx, account.ID, generateTestPublicKey())
		require.NoError(tb, err)

		err = siaSvc.RegisterSlab(ctx, appAccount.ID, "slab1")
		require.NoError(tb, err)

		err = siaSvc.RegisterSlab(ctx, appAccount.ID, "slab2")
		require.NoError(tb, err)

		slabs, err := siaSvc.ListSlabsByAppAccount(ctx, appAccount.ID)
		require.NoError(tb, err)
		assert.Len(tb, slabs, 2)
	}, TestOptions)
}

func TestDeleteSlab_Success(t *testing.T) {
	coreTesting.RunTestCaseWithDB(t, func(tb coreTesting.TB, ctx coreTesting.TestContext) {
		siaSvc := core.GetService[pluginCore.SiaService](ctx, pluginCore.SIA_SERVICE)

		account, err := siaSvc.RegisterAccount(ctx, 1)
		require.NoError(tb, err)

		appAccount, err := siaSvc.RegisterAppAccount(ctx, account.ID, generateTestPublicKey())
		require.NoError(tb, err)

		err = siaSvc.RegisterSlab(ctx, appAccount.ID, "abc123def456")
		require.NoError(tb, err)

		err = siaSvc.DeleteSlab(ctx, appAccount.ID, "abc123def456")
		require.NoError(tb, err)

		slabs, err := siaSvc.ListSlabsByAppAccount(ctx, appAccount.ID)
		require.NoError(tb, err)
		assert.Len(tb, slabs, 0)
	}, TestOptions)
}

func TestDeleteSlab_NotFound(t *testing.T) {
	coreTesting.RunTestCaseWithDB(t, func(tb coreTesting.TB, ctx coreTesting.TestContext) {
		siaSvc := core.GetService[pluginCore.SiaService](ctx, pluginCore.SIA_SERVICE)

		account, err := siaSvc.RegisterAccount(ctx, 1)
		require.NoError(tb, err)

		appAccount, err := siaSvc.RegisterAppAccount(ctx, account.ID, generateTestPublicKey())
		require.NoError(tb, err)

		err = siaSvc.DeleteSlab(ctx, appAccount.ID, "nonexistent")
		require.NoError(tb, err)
	}, TestOptions)
}

func TestDeleteSlab_OnlyDeletesTarget(t *testing.T) {
	coreTesting.RunTestCaseWithDB(t, func(tb coreTesting.TB, ctx coreTesting.TestContext) {
		siaSvc := core.GetService[pluginCore.SiaService](ctx, pluginCore.SIA_SERVICE)

		account, err := siaSvc.RegisterAccount(ctx, 1)
		require.NoError(tb, err)

		appAccount, err := siaSvc.RegisterAppAccount(ctx, account.ID, generateTestPublicKey())
		require.NoError(tb, err)

		err = siaSvc.RegisterSlab(ctx, appAccount.ID, "slab1")
		require.NoError(tb, err)
		err = siaSvc.RegisterSlab(ctx, appAccount.ID, "slab2")
		require.NoError(tb, err)

		err = siaSvc.DeleteSlab(ctx, appAccount.ID, "slab1")
		require.NoError(tb, err)

		slabs, err := siaSvc.ListSlabsByAppAccount(ctx, appAccount.ID)
		require.NoError(tb, err)
		assert.Len(tb, slabs, 1)
		assert.Equal(tb, "slab2", slabs[0].SlabID)
	}, TestOptions)
}

func TestRetireSlab_OtherAppAccountStillTracks(t *testing.T) {
	coreTesting.RunTestCaseWithDB(t, func(tb coreTesting.TB, ctx coreTesting.TestContext) {
		siaSvc := core.GetService[pluginCore.SiaService](ctx, pluginCore.SIA_SERVICE)

		account, err := siaSvc.RegisterAccount(ctx, 1)
		require.NoError(tb, err)

		appAccount1, err := siaSvc.RegisterAppAccount(ctx, account.ID, generateTestPublicKey())
		require.NoError(tb, err)
		appAccount2, err := siaSvc.RegisterAppAccount(ctx, account.ID, generateTestPublicKey())
		require.NoError(tb, err)

		require.NoError(tb, siaSvc.RegisterSlab(ctx, appAccount1.ID, "slab1"))
		require.NoError(tb, siaSvc.RegisterSlab(ctx, appAccount2.ID, "slab1"))
		require.NoError(tb, siaSvc.RegisterSlab(ctx, appAccount1.ID, "slab2"))

		// Retiring app 1's row still leaves app 2 tracking slab1.
		stillTracked, err := siaSvc.RetireSlab(ctx, 1, appAccount1.ID, "slab1")
		require.NoError(tb, err)
		assert.True(tb, stillTracked)

		slabs, err := siaSvc.ListSlabsByAppAccount(ctx, appAccount1.ID)
		require.NoError(tb, err)
		assert.Len(tb, slabs, 1, "only the retired slab row is gone")
		assert.Equal(tb, "slab2", slabs[0].SlabID)

		stillTracked, err = siaSvc.RetireSlab(ctx, 1, appAccount2.ID, "slab1")
		require.NoError(tb, err)
		assert.False(tb, stillTracked)
	}, TestOptions)
}

func TestRetireSlab_IgnoresOtherUsers(t *testing.T) {
	coreTesting.RunTestCaseWithDB(t, func(tb coreTesting.TB, ctx coreTesting.TestContext) {
		siaSvc := core.GetService[pluginCore.SiaService](ctx, pluginCore.SIA_SERVICE)

		account1, err := siaSvc.RegisterAccount(ctx, 1)
		require.NoError(tb, err)
		account2, err := siaSvc.RegisterAccount(ctx, 2)
		require.NoError(tb, err)

		appAccount1, err := siaSvc.RegisterAppAccount(ctx, account1.ID, generateTestPublicKey())
		require.NoError(tb, err)
		appAccount2, err := siaSvc.RegisterAppAccount(ctx, account2.ID, generateTestPublicKey())
		require.NoError(tb, err)

		require.NoError(tb, siaSvc.RegisterSlab(ctx, appAccount1.ID, "slab1"))
		require.NoError(tb, siaSvc.RegisterSlab(ctx, appAccount2.ID, "slab1"))

		// Another user pinning the same slab never keeps this user's pin.
		stillTracked, err := siaSvc.RetireSlab(ctx, 1, appAccount1.ID, "slab1")
		require.NoError(tb, err)
		assert.False(tb, stillTracked)

		// The other user's row is untouched.
		slabs, err := siaSvc.ListSlabsByAppAccount(ctx, appAccount2.ID)
		require.NoError(tb, err)
		assert.Len(tb, slabs, 1)
	}, TestOptions)
}

// TestRetireSlabIfUnreferenced_KeepsReferencedSlab: the object delete picks its
// candidates in an earlier read, so a slab that another object of the account
// references must survive the retire instead of being freed underneath it.
func TestRetireSlabIfUnreferenced_KeepsReferencedSlab(t *testing.T) {
	coreTesting.RunTestCaseWithDB(t, func(tb coreTesting.TB, ctx coreTesting.TestContext) {
		// The guarded retire is internal to the service; the interface only
		// exposes RetireSlab for the slab-unpin handler.
		siaSvc := core.GetService[pluginCore.SiaService](ctx, pluginCore.SIA_SERVICE).(*SiaService)

		account, err := siaSvc.RegisterAccount(ctx, 1)
		require.NoError(tb, err)

		appAccount, err := siaSvc.RegisterAppAccount(ctx, account.ID, generateTestPublicKey())
		require.NoError(tb, err)

		require.NoError(tb, siaSvc.RegisterSlab(ctx, appAccount.ID, "slab1"))
		require.NoError(tb, siaSvc.RegisterObject(ctx, appAccount.ID, "obj1", []string{"slab1"}))

		// obj1 still holds the edge, so the retire must leave the row alone and
		// report the slab as tracked.
		stillTracked, err := siaSvc.RetireSlabIfUnreferenced(ctx, 1, appAccount.ID, "slab1")
		require.NoError(tb, err)
		assert.True(tb, stillTracked)

		slabs, err := siaSvc.ListSlabsByAppAccount(ctx, appAccount.ID)
		require.NoError(tb, err)
		assert.Len(tb, slabs, 1, "a referenced slab keeps its row")

		// Once the object is gone the same call retires it for real.
		require.NoError(tb, siaSvc.DeleteObject(ctx, appAccount.ID, "obj1"))

		stillTracked, err = siaSvc.RetireSlabIfUnreferenced(ctx, 1, appAccount.ID, "slab1")
		require.NoError(tb, err)
		assert.False(tb, stillTracked)

		slabs, err = siaSvc.ListSlabsByAppAccount(ctx, appAccount.ID)
		require.NoError(tb, err)
		assert.Empty(tb, slabs)
	}, TestOptions)
}

func TestListSlabsByAppAccount_Empty(t *testing.T) {
	coreTesting.RunTestCaseWithDB(t, func(tb coreTesting.TB, ctx coreTesting.TestContext) {
		siaSvc := core.GetService[pluginCore.SiaService](ctx, pluginCore.SIA_SERVICE)

		account, err := siaSvc.RegisterAccount(ctx, 1)
		require.NoError(tb, err)

		appAccount, err := siaSvc.RegisterAppAccount(ctx, account.ID, generateTestPublicKey())
		require.NoError(tb, err)

		slabs, err := siaSvc.ListSlabsByAppAccount(ctx, appAccount.ID)
		require.NoError(tb, err)
		assert.Len(tb, slabs, 0)
	}, TestOptions)
}

func TestListSlabsByAppAccount_IsolatedByAccount(t *testing.T) {
	coreTesting.RunTestCaseWithDB(t, func(tb coreTesting.TB, ctx coreTesting.TestContext) {
		siaSvc := core.GetService[pluginCore.SiaService](ctx, pluginCore.SIA_SERVICE)

		account, err := siaSvc.RegisterAccount(ctx, 1)
		require.NoError(tb, err)

		appAccount1, err := siaSvc.RegisterAppAccount(ctx, account.ID, generateTestPublicKey())
		require.NoError(tb, err)
		appAccount2, err := siaSvc.RegisterAppAccount(ctx, account.ID, generateTestPublicKey())
		require.NoError(tb, err)

		err = siaSvc.RegisterSlab(ctx, appAccount1.ID, "shared-slab")
		require.NoError(tb, err)
		err = siaSvc.RegisterSlab(ctx, appAccount2.ID, "shared-slab")
		require.NoError(tb, err)

		slabs1, err := siaSvc.ListSlabsByAppAccount(ctx, appAccount1.ID)
		require.NoError(tb, err)
		assert.Len(tb, slabs1, 1)

		slabs2, err := siaSvc.ListSlabsByAppAccount(ctx, appAccount2.ID)
		require.NoError(tb, err)
		assert.Len(tb, slabs2, 1)
	}, TestOptions)
}

func TestDeleteSlabsByAppAccount_Success(t *testing.T) {
	coreTesting.RunTestCaseWithDB(t, func(tb coreTesting.TB, ctx coreTesting.TestContext) {
		siaSvc := core.GetService[pluginCore.SiaService](ctx, pluginCore.SIA_SERVICE)

		account, err := siaSvc.RegisterAccount(ctx, 1)
		require.NoError(tb, err)

		appAccount, err := siaSvc.RegisterAppAccount(ctx, account.ID, generateTestPublicKey())
		require.NoError(tb, err)

		err = siaSvc.RegisterSlab(ctx, appAccount.ID, "slab1")
		require.NoError(tb, err)
		err = siaSvc.RegisterSlab(ctx, appAccount.ID, "slab2")
		require.NoError(tb, err)

		err = siaSvc.DeleteSlabsByAppAccount(ctx, appAccount.ID)
		require.NoError(tb, err)

		slabs, err := siaSvc.ListSlabsByAppAccount(ctx, appAccount.ID)
		require.NoError(tb, err)
		assert.Len(tb, slabs, 0)
	}, TestOptions)
}

func TestDeleteSlabsByAppAccount_DoesNotAffectOtherAccounts(t *testing.T) {
	coreTesting.RunTestCaseWithDB(t, func(tb coreTesting.TB, ctx coreTesting.TestContext) {
		siaSvc := core.GetService[pluginCore.SiaService](ctx, pluginCore.SIA_SERVICE)

		account, err := siaSvc.RegisterAccount(ctx, 1)
		require.NoError(tb, err)

		appAccount1, err := siaSvc.RegisterAppAccount(ctx, account.ID, generateTestPublicKey())
		require.NoError(tb, err)
		appAccount2, err := siaSvc.RegisterAppAccount(ctx, account.ID, generateTestPublicKey())
		require.NoError(tb, err)

		err = siaSvc.RegisterSlab(ctx, appAccount1.ID, "slab1")
		require.NoError(tb, err)
		err = siaSvc.RegisterSlab(ctx, appAccount2.ID, "slab2")
		require.NoError(tb, err)

		err = siaSvc.DeleteSlabsByAppAccount(ctx, appAccount1.ID)
		require.NoError(tb, err)

		slabs2, err := siaSvc.ListSlabsByAppAccount(ctx, appAccount2.ID)
		require.NoError(tb, err)
		assert.Len(tb, slabs2, 1)
		assert.Equal(tb, "slab2", slabs2[0].SlabID)
	}, TestOptions)
}
