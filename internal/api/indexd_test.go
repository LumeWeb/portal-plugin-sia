package api

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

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
	indexdApp "go.sia.tech/indexd/api/app"
	"go.sia.tech/indexd/sharing"
	"go.sia.tech/indexd/slabs"
	"go.uber.org/zap"
	"gorm.io/gorm"
)

func TestPinSlab_Success(t *testing.T) {
	coreTesting.RunTestCase(t, func(tb coreTesting.TB, ctx coreTesting.TestContext) {
		helper := newMockHelper(t, ctx)
		sk, _ := helper.setupSignedAccount()

		params := newTestSlabPinParams(t)
		reqBody := mustMarshalJSON(t, []slabs.SlabPinParams{params})
		resp := helper.makeSignedRequest(http.MethodPost, "/slabs", sk, reqBody)

		assert.Equal(t, http.StatusOK, resp.Code)
	}, TestOptions)
}

func TestPinSlab_ValidationError(t *testing.T) {
	coreTesting.RunTestCase(t, func(tb coreTesting.TB, ctx coreTesting.TestContext) {
		helper := newMockHelper(t, ctx)
		sk, _ := helper.setupSignedAccount()

		resp := helper.makeSignedRequest(http.MethodPost, "/slabs", sk, []byte("invalid json"))

		assert.Equal(t, http.StatusBadRequest, resp.Code)
	}, TestOptions)
}

func TestPinSlab_AuthError(t *testing.T) {
	coreTesting.RunTestCase(t, func(tb coreTesting.TB, ctx coreTesting.TestContext) {
		helper := newMockHelper(t, ctx)

		params := newTestSlabPinParams(t)
		reqBody := mustMarshalJSON(t, []slabs.SlabPinParams{params})
		resp := helper.makeRequest(http.MethodPost, "/slabs", reqBody)

		assert.Equal(t, http.StatusUnauthorized, resp.Code)
	}, TestOptions)
}

// TestUnpinSlab_KeepsPinWhenOtherAppTracksSlab covers the pin/refcount mismatch:
// a Portal pin belongs to a user, an indexd pin belongs to an app key. When the
// user has a second app that still pins the same slab, unpinning through the
// first app must not release the user's pin, the upload, or their quota.
func TestUnpinSlab_KeepsPinWhenOtherAppTracksSlab(t *testing.T) {
	coreTesting.RunTestCase(t, func(tb coreTesting.TB, ctx coreTesting.TestContext) {
		helper := newMockHelper(t, ctx)

		// The user's other app still pins this slab. Register before
		// setupSignedAccount: it installs a broad default for the same call.
		mockSiaService := core.GetService[*siaMocks.MockSiaService](ctx, pluginCore.SIA_SERVICE)
		mockSiaService.EXPECT().RetireSlab(mock.Anything, uint(TestUserID), uint(1), mock.AnythingOfType("string")).Return(true, nil).Once()

		sk, _ := helper.setupSignedAccount()
		params := newTestSlabPinParams(t)

		resp := helper.makeSignedRequest(http.MethodDelete, "/slabs/"+formatSlabID(params), sk, nil)
		assert.Equal(t, http.StatusNoContent, resp.Code)

		mockPinSvc := core.GetService[*coreMocks.MockPinService](ctx, core.PIN_SERVICE)
		mockUploadSvc := core.GetService[*coreMocks.MockUploadService](ctx, core.UPLOAD_SERVICE)

		mockPinSvc.AssertNotCalled(tb, "DeletePin", mock.Anything, mock.Anything)
		mockUploadSvc.AssertNotCalled(tb, "DeleteUpload", mock.Anything, mock.Anything)
	}, TestOptions)
}

// TestUnpinSlab_ReleasesPinWhenLastAppUnpins is the other half of the refcount:
// once no app account of the user tracks the slab, the pin and upload go away.
func TestUnpinSlab_ReleasesPinWhenLastAppUnpins(t *testing.T) {
	coreTesting.RunTestCase(t, func(tb coreTesting.TB, ctx coreTesting.TestContext) {
		helper := newMockHelper(t, ctx)
		sk, _ := helper.setupSignedAccount()
		params := newTestSlabPinParams(t)

		resp := helper.makeSignedRequest(http.MethodDelete, "/slabs/"+formatSlabID(params), sk, nil)
		assert.Equal(t, http.StatusNoContent, resp.Code)

		mockPinSvc := core.GetService[*coreMocks.MockPinService](ctx, core.PIN_SERVICE)
		mockUploadSvc := core.GetService[*coreMocks.MockUploadService](ctx, core.UPLOAD_SERVICE)

		mockPinSvc.AssertCalled(tb, "DeletePin", mock.Anything, mock.Anything)
		mockUploadSvc.AssertCalled(tb, "DeleteUpload", mock.Anything, mock.Anything)
	}, TestOptions)
}

// TestUnpinSlab_KeepsPinWhenRefcountFails checks the failure direction: when
// the refcount cannot be read the pin must stay, not be released blindly.
func TestUnpinSlab_KeepsPinWhenRefcountFails(t *testing.T) {
	coreTesting.RunTestCase(t, func(tb coreTesting.TB, ctx coreTesting.TestContext) {
		helper := newMockHelper(t, ctx)

		mockSiaService := core.GetService[*siaMocks.MockSiaService](ctx, pluginCore.SIA_SERVICE)
		mockSiaService.EXPECT().RetireSlab(mock.Anything, uint(TestUserID), uint(1), mock.AnythingOfType("string")).Return(false, assert.AnError).Once()

		sk, _ := helper.setupSignedAccount()
		params := newTestSlabPinParams(t)

		resp := helper.makeSignedRequest(http.MethodDelete, "/slabs/"+formatSlabID(params), sk, nil)
		assert.Equal(t, http.StatusNoContent, resp.Code)

		mockPinSvc := core.GetService[*coreMocks.MockPinService](ctx, core.PIN_SERVICE)
		mockPinSvc.AssertNotCalled(tb, "DeletePin", mock.Anything, mock.Anything)
	}, TestOptions)
}

func TestUnpinSlab_Success(t *testing.T) {
	coreTesting.RunTestCase(t, func(tb coreTesting.TB, ctx coreTesting.TestContext) {
		helper := newMockHelper(t, ctx)
		sk, _ := helper.setupSignedAccount()

		params := newTestSlabPinParams(t)
		slabID := formatSlabID(params)
		resp := helper.makeSignedRequest(http.MethodDelete, fmt.Sprintf("/slabs/%s", slabID), sk, nil)

		assert.Equal(t, http.StatusNoContent, resp.Code)
	}, TestOptions)
}

func TestUnpinSlab_NotFound(t *testing.T) {
	coreTesting.RunTestCase(t, func(tb coreTesting.TB, ctx coreTesting.TestContext) {
		helper := newMockHelper(t, ctx)
		sk, _ := helper.setupSignedAccount()

		slabID := nonexistentSlabID
		resp := helper.makeSignedRequest(http.MethodDelete, fmt.Sprintf("/slabs/%s", slabID), sk, nil)

		assert.Equal(t, http.StatusNotFound, resp.Code)
	}, TestOptions)
}

func TestUnpinSlab_AuthError(t *testing.T) {
	coreTesting.RunTestCase(t, func(tb coreTesting.TB, ctx coreTesting.TestContext) {
		helper := newMockHelper(t, ctx)

		params := newTestSlabPinParams(t)
		slabID := formatSlabID(params)
		resp := helper.makeRequest(http.MethodDelete, fmt.Sprintf("/slabs/%s", slabID), nil)

		assert.Equal(t, http.StatusUnauthorized, resp.Code)
	}, TestOptions)
}

// TestPruneSlabs_ForwardsBeforeCutoff checks that local prune mirrors the
// cutoff indexd applied. indexd reads the 'before' query parameter in
// RFC3339(Nano); its own client sends it that way (api.WithBefore).
func TestPruneSlabs_ForwardsBeforeCutoff(t *testing.T) {
	coreTesting.RunTestCase(t, func(tb coreTesting.TB, ctx coreTesting.TestContext) {
		helper := newMockHelper(t, ctx)

		before := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)

		// Register before setupSignedAccount: it adds a broad Maybe()
		// expectation for the same call and the first match wins.
		mockSiaService := core.GetService[*siaMocks.MockSiaService](ctx, pluginCore.SIA_SERVICE)
		mockSiaService.EXPECT().PruneSlabsBefore(mock.Anything, uint(1), mock.MatchedBy(func(got time.Time) bool {
			return got.Equal(before)
		})).Return(nil).Once()

		sk, _ := helper.setupSignedAccount()

		resp := helper.makeSignedRequest(http.MethodPost,
			"/slabs/prune?before="+before.Format(time.RFC3339Nano), sk, nil)
		assert.Equal(t, http.StatusNoContent, resp.Code)
	}, TestOptions)
}

// TestPruneSlabs_DefaultsToIndexdWindow checks that a prune without 'before'
// mirrors indexd's default 72h window instead of pruning everything orphaned.
// TestPruneSlabs_UnparseableBeforeSkipsLocalPrune: indexd rejects a bad
// 'before' itself. Guessing a local cutoff for a value we cannot read could
// prune slabs indexd kept, so the local mirror stays out of it.
func TestPruneSlabs_UnparseableBeforeSkipsLocalPrune(t *testing.T) {
	coreTesting.RunTestCase(t, func(tb coreTesting.TB, ctx coreTesting.TestContext) {
		helper := newMockHelper(t, ctx)
		sk, _ := helper.setupSignedAccount()

		resp := helper.makeSignedRequest(http.MethodPost, "/slabs/prune?before=not-a-time", sk, nil)
		assert.Equal(t, http.StatusNoContent, resp.Code)

		mockSiaService := core.GetService[*siaMocks.MockSiaService](ctx, pluginCore.SIA_SERVICE)
		mockSiaService.AssertNotCalled(tb, "PruneSlabsBefore", mock.Anything, mock.Anything, mock.Anything)
	}, TestOptions)
}

func TestPruneSlabs_DefaultsToIndexdWindow(t *testing.T) {
	coreTesting.RunTestCase(t, func(tb coreTesting.TB, ctx coreTesting.TestContext) {
		helper := newMockHelper(t, ctx)

		mockSiaService := core.GetService[*siaMocks.MockSiaService](ctx, pluginCore.SIA_SERVICE)
		mockSiaService.EXPECT().PruneSlabsBefore(mock.Anything, uint(1), mock.MatchedBy(func(got time.Time) bool {
			age := time.Since(got)
			return age > 71*time.Hour && age < 73*time.Hour
		})).Return(nil).Once()

		sk, _ := helper.setupSignedAccount()

		resp := helper.makeSignedRequest(http.MethodPost, "/slabs/prune", sk, nil)
		assert.Equal(t, http.StatusNoContent, resp.Code)
	}, TestOptions)
}

// TestSlabPinRecords_PerSlabSizes covers the ledger side of batch pinning:
// each pinned slab gets its own record, sized from its own params rather than
// the batch total, and repeat pins of one slab collapse to a single record
// (indexd keeps one association per account and slab).
func TestSlabPinRecords_PerSlabSizes(t *testing.T) {
	batch := twoSlabBatch(t)
	paramsByID := slabPinParamsByID(batch)

	slabIDs := []slabs.SlabID{batch[0].Digest(), batch[1].Digest(), batch[0].Digest()}
	records := slabPinRecords(paramsByID, slabIDs, zap.NewNop())

	require.Len(t, records, 2, "one record per distinct slab, not per requested pin")

	for i, record := range records {
		param := batch[i]

		expectedHash, err := internal.NewSiaHash(param.Digest().String())
		require.NoError(t, err)

		assert.Equal(t, expectedHash.Multihash(), record.storageHash.Multihash())
		assert.Equal(t, pluginCore.MimeTypeSiaSlab, record.mimeType)
		assert.Equal(t, param.DataSize(), record.size)
		assert.Equal(t, uint64(param.MinShards), record.metadata.MinShards)
		assert.Equal(t, uint64(len(param.Sectors)), record.metadata.TotalSectors)
		assert.Equal(t, param.DataSize(), record.metadata.DataSize)
		assert.Equal(t, param.Size(), record.metadata.TotalSize)
	}
}

// TestSlabPinRecords_SkipsUnknownSlab makes sure a reported slab we cannot size
// is left out of billing instead of being billed with a guessed size.
func TestSlabPinRecords_SkipsUnknownSlab(t *testing.T) {
	paramsByID := slabPinParamsByID(twoSlabBatch(t))

	records := slabPinRecords(paramsByID, []slabs.SlabID{slabs.SlabID(newTestHash256(0xFF))}, zap.NewNop())

	assert.Empty(t, records)
}

// TestUnpinSlab_ReleasesOnlyThatSlab checks that deleting one slab from a
// batch resolves to that slab's own pin and upload, so it releases that slab's
// bytes and leaves the rest of the batch accounted for.
func TestUnpinSlab_ReleasesOnlyThatSlab(t *testing.T) {
	coreTesting.RunTestCase(t, func(tb coreTesting.TB, ctx coreTesting.TestContext) {
		helper := newMockHelper(t, ctx)

		param := newTestSlabPinParams(t)

		// Register these before setupSignedAccount: it adds broad Maybe()
		// expectations for the same calls, and the first matching expectation
		// wins.
		mockPinSvc := core.GetService[*coreMocks.MockPinService](ctx, core.PIN_SERVICE)

		// Match the slab's own hash: a loose matcher would pass even if the
		// handler looked up a different slab's pin.
		expectedHash, err := internal.NewSiaHash(param.Digest().String())
		require.NoError(tb, err)
		mockPinSvc.EXPECT().GetPinByHash(mock.Anything, mock.MatchedBy(func(h core.StorageHash) bool {
			return h != nil && bytes.Equal(h.Multihash(), expectedHash.Multihash())
		}), TestUserID).
			Return(&models.Pin{
				Model:    gorm.Model{ID: 7},
				UserID:   TestUserID,
				UploadID: 7,
			}, nil).Once()

		mockUploadSvc := core.GetService[*coreMocks.MockUploadService](ctx, core.UPLOAD_SERVICE)
		mockUploadSvc.EXPECT().GetUploadByID(mock.Anything, uint(7)).
			Return(&models.Upload{
				Model:  gorm.Model{ID: 7},
				UserID: TestUserID,
				Size:   param.DataSize(),
			}, nil).Once()

		var deletedPinID uint
		mockPinSvc.EXPECT().DeletePin(mock.Anything, mock.AnythingOfType("uint")).
			Run(func(_ context.Context, pinID uint) {
				deletedPinID = pinID
			}).Return(nil).Once()

		var unpinnedPin *models.Pin
		core.Listen(ctx, event.EVENT_STORAGE_OBJECT_UNPINNED, func(e *core.CoreEvent[event.StorageObjectUnpinnedEvent]) error {
			unpinnedPin = e.Data.Pin
			return nil
		})

		sk, _ := helper.setupSignedAccount()

		resp := helper.makeSignedRequest(http.MethodDelete, "/slabs/"+formatSlabID(param), sk, nil)
		assert.Equal(t, http.StatusNoContent, resp.Code)

		assert.Equal(t, uint(7), deletedPinID, "unpin must remove only this slab's pin")
		require.NotNil(t, unpinnedPin, "unpinning a slab must release its storage usage")
		assert.Equal(t, uint(7), unpinnedPin.UploadID)
	}, TestOptions)
}

// TestPinSlab_RecordFailureKeepsUpstreamResponse: the proxied response is
// already streamed to the client when a record fails, so returning an error
// there appends error JSON to a committed 200 and breaks the client's parse.
func TestPinSlab_RecordFailureKeepsUpstreamResponse(t *testing.T) {
	coreTesting.RunTestCase(t, func(tb coreTesting.TB, ctx coreTesting.TestContext) {
		helper := newMockHelper(t, ctx)

		mockUploadSvc := core.GetService[*coreMocks.MockUploadService](ctx, core.UPLOAD_SERVICE)
		mockUploadSvc.EXPECT().SaveUpload(mock.Anything, mock.Anything).Return(errors.New("db down"))

		sk, _ := helper.setupSignedAccount()
		params := newTestSlabPinParams(t)

		resp := helper.makeSignedRequest(http.MethodPost, "/slabs", sk,
			mustMarshalJSON(t, []slabs.SlabPinParams{params}))

		assert.Equal(t, http.StatusOK, resp.Code)

		var slabIDs []slabs.SlabID
		require.NoError(tb, json.Unmarshal(resp.Body.Bytes(), &slabIDs),
			"a failed record must not append an error body to the proxied response")
		assert.Len(t, slabIDs, 1)
	}, TestOptions)
}

func TestPinObject_Success(t *testing.T) {
	coreTesting.RunTestCase(t, func(tb coreTesting.TB, ctx coreTesting.TestContext) {
		helper := newMockHelper(t, ctx)
		sk, _ := helper.setupSignedAccount()

		req := newTestPinObjectRequest(t, sk)
		reqBody := mustMarshalJSON(t, req)
		resp := helper.makeSignedRequest(http.MethodPost, "/objects", sk, reqBody)

		assert.Equal(t, http.StatusNoContent, resp.Code)
	}, TestOptions)
}

// TestPinObject_AlreadyPinnedStillRegistersObject covers the multi-app case:
// indexd is per app key and so is the mirror. When app B pins an object app A
// already pinned, the user's pin is a duplicate but B's object->slab edges are
// not, and without them a later unpin can free data B still references.
func TestPinObject_AlreadyPinnedStillRegistersObject(t *testing.T) {
	coreTesting.RunTestCase(t, func(tb coreTesting.TB, ctx coreTesting.TestContext) {
		helper := newMockHelper(t, ctx)

		// The user already has this object pinned, e.g. through another app.
		// Register before setupSignedAccount: it installs a false default and
		// the first match wins.
		mockPinSvc := core.GetService[*coreMocks.MockPinService](ctx, core.PIN_SERVICE)
		mockPinSvc.EXPECT().UploadPinnedByUser(mock.Anything, mock.Anything, mock.Anything).Return(true, nil)

		sk, _ := helper.setupSignedAccount()
		req := newTestPinObjectRequest(t, sk)

		resp := helper.makeSignedRequest(http.MethodPost, "/objects", sk, mustMarshalJSON(t, req))
		assert.Equal(t, http.StatusNoContent, resp.Code)

		mockSiaService := core.GetService[*siaMocks.MockSiaService](ctx, pluginCore.SIA_SERVICE)
		mockSiaService.AssertCalled(tb, "RegisterObject", mock.Anything, uint(1), req.ID.String(), mock.AnythingOfType("[]string"))

		// The duplicate upload and pin are still skipped.
		mockPinSvc.AssertNotCalled(tb, "CreatePin", mock.Anything, mock.Anything, mock.Anything)
	}, TestOptions)
}

func TestPinObject_ValidationError(t *testing.T) {
	coreTesting.RunTestCase(t, func(tb coreTesting.TB, ctx coreTesting.TestContext) {
		helper := newMockHelper(t, ctx)
		sk, _ := helper.setupSignedAccount()

		resp := helper.makeSignedRequest(http.MethodPost, "/objects", sk, []byte("invalid json"))

		assert.Equal(t, http.StatusBadRequest, resp.Code)
	}, TestOptions)
}

func TestUnpinObject_Success(t *testing.T) {
	coreTesting.RunTestCase(t, func(tb coreTesting.TB, ctx coreTesting.TestContext) {
		helper := newMockHelper(t, ctx)
		sk, _ := helper.setupSignedAccount()

		objReq := newTestPinObjectRequest(t, sk)
		objKey := formatObjectID(objReq)
		resp := helper.makeSignedRequest(http.MethodDelete, fmt.Sprintf("/objects/%s", objKey), sk, nil)

		assert.Equal(t, http.StatusNoContent, resp.Code)
	}, TestOptions)
}

// TestUnpinObject_ReleasesObjectSlabs: indexd's object delete unpins the slabs
// the object was the last reference to, so the handler must hand the resolved
// app account to the service instead of only dropping the mirror row.
func TestUnpinObject_ReleasesObjectSlabs(t *testing.T) {
	coreTesting.RunTestCase(t, func(tb coreTesting.TB, ctx coreTesting.TestContext) {
		helper := newMockHelper(t, ctx)

		// The signed-auth expectations are built here instead of through
		// setupSignedAccount: its loose stub for this method would match first
		// and hide the arguments under test.
		sk := types.GeneratePrivateKey()
		pk := sk.PublicKey()

		mockSiaService := core.GetService[*siaMocks.MockSiaService](ctx, pluginCore.SIA_SERVICE)
		mockSiaService.EXPECT().GetAppAccountByKey(mock.Anything, pk).Return(&db.SiaAppAccount{
			Model:        gorm.Model{ID: 7},
			SiaAccountID: 1,
			AccountKey:   db.DBAccountKeyFromPublicKey(pk),
		}, nil).Maybe()
		mockSiaService.EXPECT().GetAccountByID(mock.Anything, uint(1)).Return(
			createMockSiaAccount(TestUserID, TestAccountKey, TestConnectKey, TestQuotaKey), nil).Maybe()
		helper.SetupQuotaServiceMocks(TestUserID)
		helper.setupUploadServiceMocks()
		helper.setupPinServiceMocks()

		objKey := formatObjectID(newTestPinObjectRequest(t, sk))
		mockSiaService.EXPECT().
			DeleteObjectAndReleaseSlabs(mock.Anything, TestUserID, uint(7), objKey).
			Return(nil).Once()

		resp := helper.makeSignedRequest(http.MethodDelete, fmt.Sprintf("/objects/%s", objKey), sk, nil)

		assert.Equal(t, http.StatusNoContent, resp.Code)
		mockSiaService.AssertExpectations(tb)
	}, TestOptions)
}

// TestUnpinObject_KeepsUploadPinnedByOtherUser: portal dedupes uploads on hash
// and protocol across users, so the upload row behind this pin may also serve
// another user's pin. Dropping it would strand that pin - its upload lookup
// would fail and its quota would never be released.
func TestUnpinObject_KeepsUploadPinnedByOtherUser(t *testing.T) {
	coreTesting.RunTestCase(t, func(tb coreTesting.TB, ctx coreTesting.TestContext) {
		helper := newMockHelper(t, ctx)

		// Built inline: the shared helper's loose stubs would shadow the exact
		// expectations this test needs.
		sk := types.GeneratePrivateKey()
		pk := sk.PublicKey()

		mockSiaService := core.GetService[*siaMocks.MockSiaService](ctx, pluginCore.SIA_SERVICE)
		mockSiaService.EXPECT().GetAppAccountByKey(mock.Anything, pk).Return(&db.SiaAppAccount{
			Model:        gorm.Model{ID: 1},
			SiaAccountID: 1,
			AccountKey:   db.DBAccountKeyFromPublicKey(pk),
		}, nil).Maybe()
		mockSiaService.EXPECT().GetAccountByID(mock.Anything, uint(1)).Return(
			createMockSiaAccount(TestUserID, TestAccountKey, TestConnectKey, TestQuotaKey), nil).Maybe()
		mockSiaService.EXPECT().DeleteObjectAndReleaseSlabs(mock.Anything, TestUserID, mock.Anything, mock.Anything).Return(nil).Maybe()
		helper.SetupQuotaServiceMocks(TestUserID)

		objReq := newTestPinObjectRequest(t, sk)
		objKey := formatObjectID(objReq)

		mockPinSvc := core.GetService[*coreMocks.MockPinService](ctx, core.PIN_SERVICE)
		mockUploadSvc := core.GetService[*coreMocks.MockUploadService](ctx, core.UPLOAD_SERVICE)

		mockPinSvc.EXPECT().GetPinByHash(mock.Anything, mock.Anything, TestUserID).Return(&models.Pin{
			Model: gorm.Model{ID: 5}, UserID: TestUserID, UploadID: 9,
		}, nil).Once()
		mockUploadSvc.EXPECT().GetUploadByID(mock.Anything, uint(9)).Return(&models.Upload{
			Model: gorm.Model{ID: 9}, UserID: TestUserID, Size: 4096,
		}, nil).Once()
		mockPinSvc.EXPECT().DeletePin(mock.Anything, uint(5)).Return(nil).Once()

		// Another user still pins the same content, so the upload row stays.
		mockPinSvc.EXPECT().GetAllPinsByHash(mock.Anything, mock.Anything).Return([]*models.Pin{
			{Model: gorm.Model{ID: 5}, UserID: TestUserID, UploadID: 9},
			{Model: gorm.Model{ID: 6}, UserID: 2, UploadID: 9},
		}, nil).Once()
		mockUploadSvc.EXPECT().DeleteUpload(mock.Anything, mock.Anything).Return(nil).Maybe()

		resp := helper.makeSignedRequest(http.MethodDelete, fmt.Sprintf("/objects/%s", objKey), sk, nil)

		assert.Equal(t, http.StatusNoContent, resp.Code)
		mockPinSvc.AssertExpectations(tb)
		mockUploadSvc.AssertNotCalled(tb, "DeleteUpload", mock.Anything, mock.Anything)
	}, TestOptions)
}

// TestPreflight_MutatingRoutesAllowCors: a browser must be able to preflight a
// non-simple request before sending the signed one, otherwise the request fails
// at the CORS check instead of reaching the API.
func TestPreflight_MutatingRoutesAllowCors(t *testing.T) {
	coreTesting.RunTestCase(t, func(tb coreTesting.TB, ctx coreTesting.TestContext) {
		_ = newMockHelper(t, ctx)

		sk := types.GeneratePrivateKey()
		objKey := formatObjectID(newTestPinObjectRequest(t, sk))

		cases := []struct {
			path   string
			method string
		}{
			{"/objects/" + objKey, http.MethodDelete},
			{"/objects", http.MethodPost},
			{"/slabs", http.MethodPost},
			{"/slabs/prune", http.MethodPost},
		}

		for _, tc := range cases {
			t.Run(tc.method+" "+tc.path, func(t *testing.T) {
				req := ctx.NewAPIRequest(http.MethodOptions, tc.path, nil)
				req.Header.Set("Origin", "https://app.example.com")
				req.Header.Set("Access-Control-Request-Method", tc.method)
				req.Header.Set("Access-Control-Request-Headers", "content-type")

				rec := httptest.NewRecorder()
				ctx.Router().ServeHTTP(rec, req)

				assert.Equal(t, http.StatusNoContent, rec.Code)
				assert.Equal(t, "https://app.example.com", rec.Header().Get("Access-Control-Allow-Origin"))
				assert.Contains(t, rec.Header().Get("Access-Control-Allow-Methods"), tc.method)
				// Header names are case-insensitive and a configured allow-list
				// echoes its own casing, not the requested one.
				assert.Contains(t, strings.ToLower(rec.Header().Get("Access-Control-Allow-Headers")), "content-type")
			})
		}
	}, TestOptions)
}

func TestUnpinObject_NotFound(t *testing.T) {
	coreTesting.RunTestCase(t, func(tb coreTesting.TB, ctx coreTesting.TestContext) {
		helper := newMockHelper(t, ctx)
		sk, _ := helper.setupSignedAccount()

		mockSiaService := core.GetService[*siaMocks.MockSiaService](ctx, pluginCore.SIA_SERVICE)
		mockSiaService.EXPECT().
			DeleteObjectAndReleaseSlabs(mock.Anything, mock.Anything, mock.Anything, mock.Anything).
			Return(nil).Maybe()

		objKey := nonexistentObjKey
		resp := helper.makeSignedRequest(http.MethodDelete, fmt.Sprintf("/objects/%s", objKey), sk, nil)

		assert.Equal(t, http.StatusNotFound, resp.Code)
		mockSiaService.AssertNotCalled(tb, "DeleteObjectAndReleaseSlabs", mock.Anything, mock.Anything, mock.Anything, mock.Anything)
	}, TestOptions)
}

func TestAuthConnect_Success(t *testing.T) {
	coreTesting.RunTestCase(t, func(tb coreTesting.TB, ctx coreTesting.TestContext) {
		helper := newMockHelper(t, ctx)
		token, _ := helper.SetupAuthenticatedTest()

		reqBody := indexdApp.ApproveAppRequest{Approve: true}
		resp := helper.makeAuthenticatedRequest(http.MethodPost, "/auth/connect/test-request-id", token, mustMarshalJSON(t, reqBody))

		assert.Equal(t, http.StatusNoContent, resp.Code)
	}, TestOptions)
}

func TestAuthConnect_Reject(t *testing.T) {
	coreTesting.RunTestCase(t, func(tb coreTesting.TB, ctx coreTesting.TestContext) {
		helper := newMockHelper(t, ctx)
		token, _ := helper.SetupAuthenticatedTest()

		mockSiaService := core.GetService[*siaMocks.MockSiaService](ctx, pluginCore.SIA_SERVICE)
		mockSiaService.EXPECT().DeleteAuthRequest(mock.Anything, "test-request-id").Return(nil)

		reqBody := indexdApp.ApproveAppRequest{Approve: false}
		resp := helper.makeAuthenticatedRequest(http.MethodPost, "/auth/connect/test-request-id", token, mustMarshalJSON(t, reqBody))

		assert.Equal(t, http.StatusNoContent, resp.Code)
	}, TestOptions)
}

func TestAuthConnect_InvalidRequest(t *testing.T) {
	coreTesting.RunTestCase(t, func(tb coreTesting.TB, ctx coreTesting.TestContext) {
		helper := newMockHelper(t, ctx)
		token, _ := helper.SetupAuthenticatedTest()

		resp := helper.makeAuthenticatedRequest(http.MethodPost, "/auth/connect/test-request-id", token, []byte("invalid json"))

		assert.Equal(t, http.StatusBadRequest, resp.Code)
	}, TestOptions)
}

func TestAuthConnectInit_Success(t *testing.T) {
	coreTesting.RunTestCase(t, func(tb coreTesting.TB, ctx coreTesting.TestContext) {
		helper := newMockHelper(t, ctx)

		reqBody := indexdApp.RegisterAppRequest{
			Info: indexdApp.Info{Name: "test-app"},
		}
		resp := helper.makeRequest(http.MethodPost, "/auth/connect", mustMarshalJSON(t, reqBody))

		assert.Equal(t, http.StatusOK, resp.Code)

		var result indexdApp.RegisterAppResponse
		assert.NoError(t, json.Unmarshal(resp.Body.Bytes(), &result))
		assert.NotEmpty(t, result.ResponseURL)
		assert.NotEmpty(t, result.StatusURL)
		assert.NotEmpty(t, result.RegisterURL)
	}, TestOptions)
}

func TestAuthConnectUI_UnauthenticatedRedirect(t *testing.T) {
	coreTesting.RunTestCase(t, func(tb coreTesting.TB, ctx coreTesting.TestContext) {
		helper := newMockHelper(t, ctx)

		resp := helper.makeRequest(http.MethodGet, "/auth/connect/test-request-id", nil)

		assert.Equal(t, http.StatusFound, resp.Code)
		loc := resp.Header().Get("Location")
		assert.Contains(t, loc, "/app-login")
		assert.Contains(t, loc, "to=")
		assert.Contains(t, loc, "app=Test+App")
		// Verify the full Sia subdomain URL is in the redirect, not just the path.
		// url.Values.Encode() URL-encodes the value, so / becomes %2F.
		assert.Contains(t, loc, "%2Fauth%2Fconnect%2Ftest-request-id")
	}, TestOptions)
}

func TestAuthConnectUI_AuthenticatedRendersPage(t *testing.T) {
	coreTesting.RunTestCase(t, func(tb coreTesting.TB, ctx coreTesting.TestContext) {
		helper := newMockHelper(t, ctx)
		token, _ := helper.SetupAuthenticatedTest()

		resp := helper.makeAuthenticatedRequest(http.MethodGet, "/auth/connect/test-request-id", token, nil)

		assert.Equal(t, http.StatusOK, resp.Code)
		assert.Contains(t, resp.Header().Get("Content-Type"), "text/html")
		body := resp.Body.String()
		assert.Contains(t, body, `src="https://example.com/logo.png"`)
		assert.Contains(t, body, "Test App")
		assert.Contains(t, body, "A test application")
		assert.NotContains(t, body, "result-btn")
		assert.NotContains(t, body, "Return to app")
	}, TestOptions)
}

func TestParseAuthConnectHTML(t *testing.T) {
	html := fakeIndexdAuthConnectHTML("My App", "My Description", "https://example.com/logo.png", "https://callback.example.com")

	data, err := parseAuthConnectHTML(html)
	assert.NoError(t, err)
	assert.Equal(t, "https://example.com/logo.png", data.AppLogoURL)
	assert.Equal(t, "My App", data.AppName)
	assert.Equal(t, "My Description", data.AppDescription)
	assert.Equal(t, "https://callback.example.com", data.CallbackURL)
}

func TestAuthConnectStatus_Success(t *testing.T) {
	coreTesting.RunTestCase(t, func(tb coreTesting.TB, ctx coreTesting.TestContext) {
		helper := newMockHelper(t, ctx)

		resp := helper.makeRequest(http.MethodGet, "/auth/connect/test-request-id/status", nil)

		assert.Equal(t, http.StatusOK, resp.Code)

		var result indexdApp.AuthConnectStatusResponse
		assert.NoError(t, json.Unmarshal(resp.Body.Bytes(), &result))
	}, TestOptions)
}

func TestAuthConnectRegister_Success(t *testing.T) {
	coreTesting.RunTestCase(t, func(tb coreTesting.TB, ctx coreTesting.TestContext) {
		helper := newMockHelper(t, ctx)
		mockSiaService := core.GetService[*siaMocks.MockSiaService](ctx, pluginCore.SIA_SERVICE)

		authReq := &db.AuthRequest{
			RequestID: "test-request-id",
			UserID:    TestUserID,
		}
		mockSiaService.EXPECT().GetAuthRequest(mock.Anything, "test-request-id").Return(authReq, nil)
		siaAccount := &db.SiaAccount{Model: gorm.Model{ID: 2}, UserID: TestUserID}
		mockSiaService.EXPECT().GetAccount(mock.Anything, TestUserID).Return(siaAccount, nil)
		mockSiaService.EXPECT().RegisterAppAccount(mock.Anything, uint(2), mock.AnythingOfType("types.PublicKey")).Return(&db.SiaAppAccount{}, nil)
		mockSiaService.EXPECT().DeleteAuthRequest(mock.Anything, "test-request-id").Return(nil)

		sk := types.GeneratePrivateKey()
		pk := sk.PublicKey()
		reqBody := indexdApp.RegisterAppKeyRequest{
			AppKey:    pk,
			Signature: sk.SignHash(types.Hash256{}),
		}
		resp := helper.makeRequest(http.MethodPost, "/auth/connect/test-request-id/register", mustMarshalJSON(t, reqBody))

		assert.Equal(t, http.StatusNoContent, resp.Code)
	}, TestOptions)
}

func TestCreateSharingKey_Success(t *testing.T) {
	coreTesting.RunTestCase(t, func(tb coreTesting.TB, ctx coreTesting.TestContext) {
		helper := newMockHelper(t, ctx)
		sk, _ := helper.setupSignedAccount()

		reqBody := mustMarshalJSON(t, sharing.KeyRequest{
			PublicKey:   sk.PublicKey(),
			Nonce:       sharing.Nonce{1, 2, 3},
			Description: "test sharing key",
		})
		resp := helper.makeSignedRequest(http.MethodPost, "/sharing", sk, reqBody)

		assert.Equal(t, http.StatusOK, resp.Code)
	}, TestOptions)
}

func TestListSharingKeys_Success(t *testing.T) {
	coreTesting.RunTestCase(t, func(tb coreTesting.TB, ctx coreTesting.TestContext) {
		helper := newMockHelper(t, ctx)
		sk, _ := helper.setupSignedAccount()

		resp := helper.makeSignedRequest(http.MethodGet, "/sharing", sk, nil)

		assert.Equal(t, http.StatusOK, resp.Code)
	}, TestOptions)
}

func TestGetSharingKey_Success(t *testing.T) {
	coreTesting.RunTestCase(t, func(tb coreTesting.TB, ctx coreTesting.TestContext) {
		helper := newMockHelper(t, ctx)
		sk, _ := helper.setupSignedAccount()

		resp := helper.makeSignedRequest(http.MethodGet, fmt.Sprintf("/sharing/%s", sk.PublicKey().String()), sk, nil)

		assert.Equal(t, http.StatusOK, resp.Code)
	}, TestOptions)
}

func TestDeleteSharingKey_Success(t *testing.T) {
	coreTesting.RunTestCase(t, func(tb coreTesting.TB, ctx coreTesting.TestContext) {
		helper := newMockHelper(t, ctx)
		sk, _ := helper.setupSignedAccount()

		resp := helper.makeSignedRequest(http.MethodDelete, fmt.Sprintf("/sharing/%s", sk.PublicKey().String()), sk, nil)

		assert.Equal(t, http.StatusNoContent, resp.Code)
	}, TestOptions)
}

func TestAttachSharedObject_Success(t *testing.T) {
	coreTesting.RunTestCase(t, func(tb coreTesting.TB, ctx coreTesting.TestContext) {
		helper := newMockHelper(t, ctx)
		sk, _ := helper.setupSignedAccount()

		reqBody := mustMarshalJSON(t, sharing.SharedObjectRequest{
			ObjectID: newTestHash256(1),
		})
		resp := helper.makeSignedRequest(http.MethodPost, fmt.Sprintf("/sharing/%s/objects", sk.PublicKey().String()), sk, reqBody)

		assert.Equal(t, http.StatusNoContent, resp.Code)
	}, TestOptions)
}

func TestListSharingKeyObjects_Success(t *testing.T) {
	coreTesting.RunTestCase(t, func(tb coreTesting.TB, ctx coreTesting.TestContext) {
		helper := newMockHelper(t, ctx)
		sk, _ := helper.setupSignedAccount()

		resp := helper.makeSignedRequest(http.MethodGet, fmt.Sprintf("/sharing/%s/objects", sk.PublicKey().String()), sk, nil)

		assert.Equal(t, http.StatusOK, resp.Code)
	}, TestOptions)
}

func TestDetachSharedObject_Success(t *testing.T) {
	coreTesting.RunTestCase(t, func(tb coreTesting.TB, ctx coreTesting.TestContext) {
		helper := newMockHelper(t, ctx)
		sk, _ := helper.setupSignedAccount()

		resp := helper.makeSignedRequest(http.MethodDelete, fmt.Sprintf("/sharing/%s/objects/%s", sk.PublicKey().String(), newTestHash256(1).String()), sk, nil)

		assert.Equal(t, http.StatusNoContent, resp.Code)
	}, TestOptions)
}

func TestGetSharedStats_Success(t *testing.T) {
	coreTesting.RunTestCase(t, func(tb coreTesting.TB, ctx coreTesting.TestContext) {
		helper := newMockHelper(t, ctx)
		sk := types.GeneratePrivateKey()

		resp := helper.makeSignedRequest(http.MethodGet, "/shared", sk, nil)

		assert.Equal(t, http.StatusOK, resp.Code)
	}, TestOptions)
}

func TestSharedListObjects_Success(t *testing.T) {
	coreTesting.RunTestCase(t, func(tb coreTesting.TB, ctx coreTesting.TestContext) {
		helper := newMockHelper(t, ctx)
		sk := types.GeneratePrivateKey()

		resp := helper.makeSignedRequest(http.MethodGet, "/shared/objects", sk, nil)

		assert.Equal(t, http.StatusOK, resp.Code)
	}, TestOptions)
}

func TestGetSharedObject_Success(t *testing.T) {
	coreTesting.RunTestCase(t, func(tb coreTesting.TB, ctx coreTesting.TestContext) {
		helper := newMockHelper(t, ctx)
		sk := types.GeneratePrivateKey()

		resp := helper.makeSignedRequest(http.MethodGet, fmt.Sprintf("/shared/objects/%s", newTestHash256(1).String()), sk, nil)

		assert.Equal(t, http.StatusOK, resp.Code)
	}, TestOptions)
}

func TestGetSharedHosts_Success(t *testing.T) {
	coreTesting.RunTestCase(t, func(tb coreTesting.TB, ctx coreTesting.TestContext) {
		helper := newMockHelper(t, ctx)
		sk := types.GeneratePrivateKey()

		resp := helper.makeSignedRequest(http.MethodGet, "/shared/hosts", sk, nil)

		assert.Equal(t, http.StatusOK, resp.Code)
	}, TestOptions)
}

// TestSharedRoutes_Unauthenticated verifies that requests without sharing-key
// signed-URL params are forwarded to indexd and rejected there with 401. The
// portal proxies the /shared* routes without its own auth middleware, so this
// guard confirms the upstream sharing-key auth is exercised rather than open.
func TestSharedRoutes_Unauthenticated(t *testing.T) {
	coreTesting.RunTestCase(t, func(tb coreTesting.TB, ctx coreTesting.TestContext) {
		helper := newMockHelper(t, ctx)

		paths := []string{
			"/shared",
			"/shared/objects",
			fmt.Sprintf("/shared/objects/%s", newTestHash256(1).String()),
			"/shared/hosts",
		}
		for _, p := range paths {
			resp := helper.makeRequest(http.MethodGet, p, nil)
			assert.Equal(t, http.StatusUnauthorized, resp.Code, "expected 401 for %s", p)
		}
	}, TestOptions)
}
