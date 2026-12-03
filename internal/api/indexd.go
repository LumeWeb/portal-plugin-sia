package api

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"time"

	"github.com/labstack/echo/v4"
	"github.com/prometheus/client_golang/prometheus"
	mcontext "go.lumeweb.com/portal-middleware/context"
	quotaCore "go.lumeweb.com/portal-plugin-quota/core"
	pluginCore "go.lumeweb.com/portal-plugin-sia/core"
	"go.lumeweb.com/portal-plugin-sia/internal"
	"go.lumeweb.com/portal-plugin-sia/internal/quota"
	core "go.lumeweb.com/portal/core"
	"go.lumeweb.com/portal/db/models"
	"go.sia.tech/core/types"
	indexdAPI "go.sia.tech/indexd/api"
	"go.sia.tech/indexd/slabs"
	"go.uber.org/zap"
	"gorm.io/datatypes"
)

type pinResponseParser func(*responseRecorder) ([]pinRecord, error)

// pinRecord is a single billing entry: one upload row, one pin row and one
// storage usage event. A batch POST /slabs produces one record per slab,
// because indexd stores, accounts for and unpins slabs one ID at a time.
type pinRecord struct {
	storageHash core.StorageHash
	mimeType    string
	size        uint64
	metadata    quotaCore.SlabMetadata
}

// alreadyPinned checks if the given hash is already pinned for the user,
// returning true if so. Used to skip duplicate recording on re-pin.
func (a *API) alreadyPinned(ctx context.Context, hash core.StorageHash, userID uint) bool {
	pinned, err := a.pinSvc.UploadPinnedByUser(ctx, hash, userID)
	if err != nil {
		a.Logger().Error("failed to check pin existence", zap.Error(err))
		return false
	}
	return pinned
}

// pinAndRecord proxies a pin request to indexd and records local billing for
// what indexd confirmed as pinned. dataSize is the pre-flight quota size for the
// whole request; the per-record sizes come from parseResponse.
// The returned error is for failures that happen before the response is
// streamed. recordFailed reports a pin that could not be recorded after the
// upstream call already succeeded, so callers can count it as a failure without
// writing an error into a committed response.
func (a *API) pinAndRecord(c echo.Context, dataSize uint64, knownHash core.StorageHash, parseResponse pinResponseParser) (recordFailed bool, err error) {
	userID, err := mcontext.GetUserID(c)
	if err != nil {
		return false, echo.NewHTTPError(http.StatusUnauthorized, "unauthorized")
	}

	ctx := c.Request().Context()

	// A re-pin by the same user is still proxied and mirrored: indexd and the
	// mirror are per app key, so another app pinning the same hash still needs
	// its own object->slab edges even though the user's pin already exists.
	// Only the duplicate upload/pin and its quota reservation are skipped.
	alreadyRecorded := knownHash != nil && a.alreadyPinned(ctx, knownHash, userID)

	// Objects are virtual (dataSize=0): skip quota check and event emission.
	// Storage is tracked via the slab pin, not the object pin.
	var result *quotaCore.QuotaCheckResult
	var reservationID *string
	if dataSize > 0 && !alreadyRecorded {
		result, err = quota.CheckWithReservation(ctx, a.Context(), quota.CheckTypeStorage, userID, dataSize, quota.CheckStorageQuota)
		if err != nil {
			return false, echo.NewHTTPError(http.StatusPaymentRequired, err.Error())
		}

		if result != nil && result.Reservation != nil {
			rid := result.Reservation.UUID()
			reservationID = &rid
		}
	}

	recorder := newResponseRecorder(c.Response().Writer)
	c.Response().Writer = recorder

	a.proxyHandler(c)

	if recorder.statusCode >= 400 {
		quota.ReleaseReservations(result)
		return false, nil
	}

	records, err := parseResponse(recorder)
	if err != nil {
		quota.ReleaseReservations(result)
		return false, echo.NewHTTPError(http.StatusInternalServerError, err.Error())
	}

	recorded := 0
	for _, rec := range records {
		if a.alreadyPinned(ctx, rec.storageHash, userID) {
			continue
		}

		// The reservation is a hold for the whole request. The first pin we
		// record consumes it: the quota service releases the hold and books
		// that pin's own usage in one step (handleReservationWithUsage). Every
		// later pin is booked through the plain path instead
		// (handleStorageObjectPinned records usage directly when the
		// reservation UUID is nil), so passing nil here is not skipped billing.
		var passReservationID *string
		if recorded == 0 {
			passReservationID = reservationID
		}

		// The response is already streamed to the client at this point, so a
		// failure here is reported to the caller instead of returned: an error
		// would rely on Echo ignoring writes after the response is committed.
		if err := a.recordPin(c, userID, rec, passReservationID); err != nil {
			a.Logger().Error("failed to record pin",
				zap.String("hash", rec.storageHash.String()),
				zap.Error(err))
			recordFailed = true
			continue
		}
		recorded++
	}

	if recorded == 0 {
		// Nothing was billed, so nothing may consume the reservation.
		quota.ReleaseReservations(result)
	} else if err := quota.EnforceFundingTarget(core.DetachContext(ctx), a.Context(), userID); err != nil {
		a.Logger().Error("failed to enforce funding target", zap.Error(err))
	}

	return recordFailed, nil
}

// recordPin persists the upload and pin rows for one pinned object or slab and
// emits the storage usage event that bills it. reservationID is set only when
// this pin is the one committing the request's quota reservation.
func (a *API) recordPin(c echo.Context, userID uint, rec pinRecord, reservationID *string) error {
	ctx := c.Request().Context()

	metadataJSON, err := quotaCore.EncodeSlabMetadata(datatypes.JSON{}, rec.metadata)
	if err != nil {
		return fmt.Errorf("failed to encode slab metadata: %w", err)
	}

	upload := &models.Upload{
		UserID:     userID,
		Hash:       rec.storageHash.Multihash(),
		CIDType:    rec.storageHash.CIDType(),
		MimeType:   rec.mimeType,
		Protocol:   internal.ProtocolName,
		Size:       rec.size,
		Metadata:   metadataJSON,
		UploaderIP: c.RealIP(),
	}

	if err := a.uploadSvc.SaveUpload(ctx, upload); err != nil {
		return fmt.Errorf("failed to save upload: %w", err)
	}

	createdPin, err := a.pinSvc.CreatePin(ctx, &models.Pin{
		UserID:   userID,
		UploadID: upload.ID,
	}, nil)
	if err != nil {
		return fmt.Errorf("failed to create pin: %w", err)
	}

	// Objects are virtual (size=0): their pins must not move storage usage.
	// Storage is tracked by the slab pins that hold the real data.
	if rec.size > 0 {
		quota.EmitStorageObjectPinned(ctx, a.Context(), createdPin, c.RealIP(), reservationID)
	}

	return nil
}

func (a *API) pinSlabHandler(c echo.Context) error {
	ctx, span := core.TraceMethod(c.Request().Context(), "API.pinSlabHandler")
	defer span.End()
	c.SetRequest(c.Request().WithContext(ctx))

	timer := prometheus.NewTimer(PinSlabDuration.WithLabelValues())
	defer timer.ObserveDuration()

	body, err := io.ReadAll(c.Request().Body)
	if err != nil {
		PinSlabTotal.WithLabelValues(LabelStatusError).Inc()
		return bodyReadError(err, http.StatusBadRequest)
	}

	var params []slabs.SlabPinParams
	if err := json.Unmarshal(body, &params); err != nil {
		PinSlabTotal.WithLabelValues(LabelStatusError).Inc()
		return echo.NewHTTPError(http.StatusBadRequest, "invalid request body")
	}

	// indexd pins each param as its own slab and dedupes repeat pins of the
	// same slab for an account, so this map is the set of slabs the request
	// pins - and the quota pre-check has to cover that set, once.
	paramsByID := slabPinParamsByID(params)

	var totalDataSize uint64
	for _, sp := range paramsByID {
		totalDataSize += sp.DataSize()
	}

	c.Request().Body = io.NopCloser(bytes.NewReader(body))

	recordFailed, err := a.pinAndRecord(c, totalDataSize, nil, func(recorder *responseRecorder) ([]pinRecord, error) {
		var slabIDs []slabs.SlabID
		if err := json.Unmarshal(recorder.body.Bytes(), &slabIDs); err != nil || len(slabIDs) == 0 {
			return nil, fmt.Errorf("failed to parse slab IDs from response")
		}

		if appAccountID, ok := getSiaAppAccountID(c); ok {
			for _, sid := range slabIDs {
				if err := a.siaSvc.RegisterSlab(ctx, appAccountID, sid.String()); err != nil {
					a.Logger().Error("failed to register slab", zap.String("slabID", sid.String()), zap.Error(err))
				}
			}
		}

		return slabPinRecords(paramsByID, slabIDs, a.Logger().Logger), nil
	})

	if err != nil {
		PinSlabTotal.WithLabelValues(LabelStatusError).Inc()
		return err
	}
	if recordFailed {
		PinSlabTotal.WithLabelValues(LabelStatusError).Inc()
		return nil
	}

	PinSlabTotal.WithLabelValues(LabelStatusSuccess).Inc()
	return nil
}

// slabPinParamsByID indexes pin params by the slab ID indexd derives for them.
// indexd keys a pinned slab on that digest and keeps one association per
// account and slab, so duplicate params in a batch are still a single slab.
func slabPinParamsByID(params []slabs.SlabPinParams) map[slabs.SlabID]slabs.SlabPinParams {
	byID := make(map[slabs.SlabID]slabs.SlabPinParams, len(params))
	for _, sp := range params {
		byID[sp.Digest()] = sp
	}
	return byID
}

// slabPinRecords builds one billing record per slab indexd reported as pinned.
// Each record is sized from its own params (MinShards*SectorSize of data across
// len(Sectors) sectors), never from the batch total, so it stays correct when
// indexd unpins slabs individually. A reported slab ID that matches no request
// param is skipped: preferring a guess at its size would bill the wrong bytes.
func slabPinRecords(paramsByID map[slabs.SlabID]slabs.SlabPinParams, slabIDs []slabs.SlabID, logger *zap.Logger) []pinRecord {
	records := make([]pinRecord, 0, len(slabIDs))
	seen := make(map[slabs.SlabID]struct{}, len(slabIDs))

	for _, id := range slabIDs {
		if _, duplicate := seen[id]; duplicate {
			continue
		}
		seen[id] = struct{}{}

		sp, ok := paramsByID[id]
		if !ok {
			logger.Error("pinned slab has no matching pin params", zap.String("slabID", id.String()))
			continue
		}

		storageHash, err := internal.NewSiaHash(id.String())
		if err != nil {
			logger.Error("invalid slab ID in pin response", zap.String("slabID", id.String()), zap.Error(err))
			continue
		}

		records = append(records, pinRecord{
			storageHash: storageHash,
			mimeType:    pluginCore.MimeTypeSiaSlab,
			size:        sp.DataSize(),
			metadata: quotaCore.SlabMetadata{
				MinShards:    uint64(sp.MinShards),
				TotalSectors: uint64(len(sp.Sectors)),
				DataSize:     sp.DataSize(),
				TotalSize:    sp.Size(),
			},
		})
	}

	return records
}

func (a *API) pinObjectHandler(c echo.Context) error {
	ctx, span := core.TraceMethod(c.Request().Context(), "API.pinObjectHandler")
	defer span.End()
	c.SetRequest(c.Request().WithContext(ctx))

	timer := prometheus.NewTimer(PinObjectDuration.WithLabelValues())
	defer timer.ObserveDuration()

	body, err := io.ReadAll(c.Request().Body)
	if err != nil {
		PinObjectTotal.WithLabelValues(LabelStatusError).Inc()
		return bodyReadError(err, http.StatusBadRequest)
	}

	var req slabs.PinObjectRequest
	if err := json.Unmarshal(body, &req); err != nil {
		PinObjectTotal.WithLabelValues(LabelStatusError).Inc()
		return echo.NewHTTPError(http.StatusBadRequest, "invalid request body")
	}

	c.Request().Body = io.NopCloser(bytes.NewReader(body))

	objectHash, hashErr := internal.NewSiaHash(req.ID.String())
	if hashErr != nil {
		return hashErr
	}

	// Objects are virtual: they reference slabs that hold the real data.
	// Storage quota is tracked via the slab pin, not the object pin.
	// Record 0 bytes to avoid double-counting.
	recordFailed, err := a.pinAndRecord(c, 0, objectHash, func(recorder *responseRecorder) ([]pinRecord, error) {
		// Register object and its slab relationships after successful proxy
		if appAccountID, ok := getSiaAppAccountID(c); ok {
			slabIDs := make([]string, 0, len(req.Slabs))
			for _, s := range req.Slabs {
				slabIDs = append(slabIDs, s.ID.String())
			}
			if err := a.siaSvc.RegisterObject(ctx, appAccountID, req.ID.String(), slabIDs); err != nil {
				a.Logger().Error("failed to register object",
					zap.String("objectID", req.ID.String()),
					zap.Error(err))
			}
		}

		objectStorageHash, innerErr := internal.NewSiaHash(req.ID.String())
		if innerErr != nil {
			return nil, fmt.Errorf("invalid object ID: %w", innerErr)
		}

		totalDataSize := uint64(0)
		for _, slab := range req.Slabs {
			totalDataSize += uint64(slab.Length)
		}

		return []pinRecord{{
			storageHash: objectStorageHash,
			mimeType:    pluginCore.MimeTypeSiaObject,
			size:        0,
			metadata: quotaCore.SlabMetadata{
				MinShards:    0,
				TotalSectors: uint64(len(req.Slabs)),
				DataSize:     totalDataSize,
				TotalSize:    totalDataSize,
			},
		}}, nil
	})

	if err != nil {
		PinObjectTotal.WithLabelValues(LabelStatusError).Inc()
		return err
	}
	if recordFailed {
		PinObjectTotal.WithLabelValues(LabelStatusError).Inc()
		return nil
	}

	PinObjectTotal.WithLabelValues(LabelStatusSuccess).Inc()
	return nil
}

func (a *API) withRecordingProxy(c echo.Context, onSuccess func(userID uint)) {
	recorder := newResponseRecorder(c.Response().Writer)
	c.Response().Writer = recorder

	a.proxyHandler(c)

	if recorder.statusCode >= 400 {
		return
	}

	userID, err := mcontext.GetUserID(c)
	if err != nil {
		return
	}

	onSuccess(userID)
}

// pruneCutoff mirrors the cutoff indexd's POST /slabs/prune applies: the
// 'before' query parameter in RFC3339(Nano), as indexd's own client sends it
// (api.WithBefore), or indexd's default window when absent. It reports false
// when the request carries a 'before' that cannot be parsed: indexd rejects
// that request itself, so the local mirror must not guess a cutoff.
func pruneCutoff(c echo.Context) (time.Time, bool) {
	raw := c.QueryParam("before")
	if raw == "" {
		return time.Now().Add(-indexdAPI.DefaultSlabPruneCutoff), true
	}
	before, err := time.Parse(time.RFC3339Nano, raw)
	if err != nil {
		return time.Time{}, false
	}
	return before, true
}

func (a *API) pruneSlabsHandler(c echo.Context) error {
	ctx, span := core.TraceMethod(c.Request().Context(), "API.pruneSlabsHandler")
	defer span.End()
	c.SetRequest(c.Request().WithContext(ctx))

	// Resolve the cutoff before proxying: indexd computes its own cutoff while
	// handling the request, so resolving ours afterwards would give a newer
	// cutoff and could prune slabs indexd kept.
	cutoff, cutoffOK := pruneCutoff(c)

	recorder := newResponseRecorder(c.Response().Writer)
	c.Response().Writer = recorder

	a.proxyHandler(c)

	// Only proceed with local cleanup if indexd prune succeeded
	if recorder.statusCode >= 400 {
		return nil
	}
	if !cutoffOK {
		a.Logger().Warn("skipping local slab prune: unparseable before cutoff",
			zap.String("before", c.QueryParam("before")))
		return nil
	}

	// Delegate to SiaService for the local mirror of indexd's prune, using the
	// same cutoff indexd applied.
	if appAccountID, ok := getSiaAppAccountID(c); ok {
		if err := a.siaSvc.PruneSlabsBefore(ctx, appAccountID, cutoff); err != nil {
			a.Logger().Error("failed to prune slabs",
				zap.Uint("appAccountID", appAccountID),
				zap.Error(err))
		}
	}

	return nil
}

func (a *API) unpinSlabHandler(c echo.Context) error {
	ctx, span := core.TraceMethod(c.Request().Context(), "API.unpinSlabHandler")
	defer span.End()
	c.SetRequest(c.Request().WithContext(ctx))

	timer := prometheus.NewTimer(UnpinSlabDuration.WithLabelValues())
	defer timer.ObserveDuration()

	ctx2 := c.Request().Context()
	a.withRecordingProxy(c, func(userID uint) {
		slabIDStr := c.Param("slabid")
		var slabID slabs.SlabID
		if err := slabID.UnmarshalText([]byte(slabIDStr)); err != nil {
			a.deletePinAndUpload(ctx2, slabIDStr, userID, c)
			return
		}

		if appAccountID, ok := getSiaAppAccountID(c); ok {
			// Retire this app key's slab row and count what the user's other
			// apps still track in one step. The Portal pin belongs to the user,
			// the indexd pin to this app key, so another app of the same user
			// pinning this slab must keep the pin, upload and quota.
			stillTracked, err := a.siaSvc.RetireSlab(ctx2, userID, appAccountID, slabID.String())
			if err != nil {
				// Keep the pin when the refcount is unknown: releasing usage
				// while the data may still be stored under-reports the user.
				a.Logger().Error("failed to retire slab; keeping pin",
					zap.String("slabID", slabID.String()), zap.Uint("userID", userID), zap.Error(err))
				return
			}
			if stillTracked {
				UnpinSlabTotal.WithLabelValues(LabelStatusSuccess).Inc()
				return
			}
		}

		a.deletePinAndUpload(ctx2, slabID.String(), userID, c)
		UnpinSlabTotal.WithLabelValues(LabelStatusSuccess).Inc()
	})

	return nil
}

func (a *API) unpinObjectHandler(c echo.Context) error {
	ctx, span := core.TraceMethod(c.Request().Context(), "API.unpinObjectHandler")
	defer span.End()
	c.SetRequest(c.Request().WithContext(ctx))

	timer := prometheus.NewTimer(UnpinObjectDuration.WithLabelValues())
	defer timer.ObserveDuration()

	ctx2 := c.Request().Context()
	a.withRecordingProxy(c, func(userID uint) {
		objKey := c.Param("key")
		var objID types.Hash256
		if err := objID.UnmarshalText([]byte(objKey)); err != nil {
			a.deletePinAndUpload(ctx2, objKey, userID, c)
			return
		}

		// indexd unpinned the slabs this object was the last reference to as
		// part of the delete, so the mirror and the user's pins must follow.
		if appAccountID, ok := getSiaAppAccountID(c); ok {
			if err := a.siaSvc.DeleteObjectAndReleaseSlabs(ctx2, userID, appAccountID, objID.String()); err != nil {
				a.Logger().Error("failed to delete object record",
					zap.String("objectID", objID.String()),
					zap.Error(err))
			}
		}

		a.deletePinAndUpload(ctx2, objID.String(), userID, c)
		UnpinObjectTotal.WithLabelValues(LabelStatusSuccess).Inc()
	})

	return nil
}

func (a *API) deletePinAndUpload(ctx context.Context, hashStr string, userID uint, c echo.Context) error {
	storageHash, err := internal.NewSiaHash(hashStr)
	if err != nil {
		return fmt.Errorf("invalid hash: %w", err)
	}

	pin, err := a.pinSvc.GetPinByHash(ctx, storageHash, userID)
	if err != nil {
		a.Logger().Error("failed to get pin for deletion",
			zap.String("hash", hashStr),
			zap.Error(err))
		return nil
	}
	if pin == nil {
		a.Logger().Debug("pin not found for deletion, already removed",
			zap.String("hash", hashStr))
		return nil
	}

	upload, err := a.uploadSvc.GetUploadByID(ctx, pin.UploadID)
	if err != nil {
		a.Logger().Error("failed to get upload for pin deletion",
			zap.String("hash", hashStr),
			zap.Error(err))
		return nil
	}
	if upload == nil {
		a.Logger().Debug("upload not found for pin deletion, already removed",
			zap.String("hash", hashStr))
		return nil
	}

	if err := a.pinSvc.DeletePin(ctx, pin.ID); err != nil {
		a.Logger().Error("failed to delete pin", zap.Error(err))
		return echo.NewHTTPError(http.StatusInternalServerError, "failed to clean up records")
	}

	// Uploads are deduped on hash and protocol for all users, so the row behind
	// this pin may also serve another user's pin. Dropping it would strand that
	// pin: its upload lookup would fail and its usage would never be released.
	if !a.uploadPinnedByOthers(ctx, pin.ID, storageHash, hashStr) {
		if err := a.uploadSvc.DeleteUpload(ctx, internal.StorageHashFromMultihash(upload.Hash)); err != nil {
			a.Logger().Error("failed to delete upload", zap.Error(err))
			return echo.NewHTTPError(http.StatusInternalServerError, "failed to clean up records")
		}
	}

	// Skip storage event for virtual object pins (Size=0).
	// Legacy object pins may have Size>0 and need quota release.
	if upload.Size > 0 {
		quota.EmitStorageObjectUnpinned(c.Request().Context(), a.Context(), pin, c.RealIP())
	}
	if err := quota.EnforceFundingTarget(core.DetachContext(ctx), a.Context(), userID); err != nil {
		a.Logger().Error("failed to enforce funding target", zap.Error(err))
	}
	return nil
}

// uploadPinnedByOthers reports whether a pin other than pinID still references
// the hash. A lookup failure counts as pinned: keeping an unreferenced upload is
// the safe side, while deleting a shared one cannot be undone.
func (a *API) uploadPinnedByOthers(ctx context.Context, pinID uint, storageHash core.StorageHash, hashStr string) bool {
	pins, err := a.pinSvc.GetAllPinsByHash(ctx, storageHash)
	if err != nil {
		a.Logger().Error("failed to list pins by hash",
			zap.String("hash", hashStr),
			zap.Error(err))
		return true
	}

	for _, pin := range pins {
		if pin.ID != pinID {
			return true
		}
	}
	return false
}

type responseRecorder struct {
	http.ResponseWriter
	statusCode int
	body       bytes.Buffer
}

func (r *responseRecorder) WriteHeader(code int) {
	r.statusCode = code
	r.ResponseWriter.WriteHeader(code)
}

func newResponseRecorder(w http.ResponseWriter) *responseRecorder {
	return &responseRecorder{ResponseWriter: w, statusCode: http.StatusOK}
}

func (r *responseRecorder) Write(b []byte) (int, error) {
	r.body.Write(b)
	return r.ResponseWriter.Write(b)
}
