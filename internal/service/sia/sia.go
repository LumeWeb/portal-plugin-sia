package sia

import (
	"context"
	"encoding/hex"
	"errors"
	"fmt"
	"sync"
	"sync/atomic"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	pluginCore "go.lumeweb.com/portal-plugin-sia/core"
	"go.lumeweb.com/portal-plugin-sia/internal"
	"go.lumeweb.com/portal-plugin-sia/internal/api/dto"
	pluginConfig "go.lumeweb.com/portal-plugin-sia/internal/config"
	siaDB "go.lumeweb.com/portal-plugin-sia/internal/db"
	"go.lumeweb.com/portal-plugin-sia/internal/events"
	"go.lumeweb.com/portal-plugin-sia/internal/quota"
	core "go.lumeweb.com/portal/core"
	db "go.lumeweb.com/portal/db"
	"go.lumeweb.com/queryutil"
	"go.lumeweb.com/queryutil/filter/builder"
	"go.sia.tech/core/rhp/v4"
	"go.sia.tech/core/types"
	"go.sia.tech/indexd/accounts"
	"go.sia.tech/indexd/api"
	"go.sia.tech/indexd/api/admin"
	"go.uber.org/zap"
	xsync "golang.org/x/sync/singleflight"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

var _ pluginCore.SiaService = (*SiaService)(nil)

type SiaService struct {
	*core.BaseComponent
	adminClient pluginCore.AdminClient
	mu          sync.Map
}

func NewSiaService() (core.Service, []core.ContextBuilderOption, error) {
	svc := &SiaService{}

	opts := core.ContextOptions(
		core.ContextWithStartupFunc(func(ctx core.Context) error {
			pluginCfg := core.GetProtocolConfig[*pluginConfig.ProtocolConfig](ctx, "sia")
			if pluginCfg != nil && pluginCfg.URL != "" && pluginCfg.Key != "" {
				svc.adminClient = admin.NewClient(pluginCfg.URL, pluginCfg.Key)
			}

			return nil
		}),
	)

	return svc, opts, nil
}

func NewSiaServiceWithAdminClient(adminClient pluginCore.AdminClient) (core.Service, []core.ContextBuilderOption, error) {
	svc := &SiaService{
		adminClient: adminClient,
	}

	return svc, core.ContextOptions(), nil
}

func (s *SiaService) ID() string {
	return pluginCore.SIA_SERVICE
}

func (s *SiaService) Start() error {
	return nil
}

// StoreAuthRequest stores a mapping between an indexd request ID and the user who
// initiated the auth request. This allows looking up the user's ConnectKey for
// approval without requiring JWT authentication.
func (s *SiaService) StoreAuthRequest(ctx context.Context, requestID string, userID uint) error {
	ctx, span := core.TraceMethod(ctx, "SiaService.StoreAuthRequest")
	defer span.End()

	ar := &siaDB.AuthRequest{
		RequestID: requestID,
		UserID:    userID,
	}

	return db.RetryableComponentTransaction(s, ctx, func(tx *gorm.DB) *gorm.DB {
		return tx.Create(ar)
	})
}

// GetAuthRequest retrieves an auth request by its request ID.
// Returns error if not found or expired.
func (s *SiaService) GetAuthRequest(ctx context.Context, requestID string) (*siaDB.AuthRequest, error) {
	ctx, span := core.TraceMethod(ctx, "SiaService.GetAuthRequest")
	defer span.End()

	var ar siaDB.AuthRequest
	err := db.RetryableComponentTransaction(s, ctx, func(tx *gorm.DB) *gorm.DB {
		return tx.Where("request_id = ?", requestID).First(&ar)
	})
	if err != nil {
		return nil, err
	}

	if ar.IsExpired() {
		return nil, fmt.Errorf("auth request expired")
	}

	return &ar, nil
}

// DeleteAuthRequest deletes an auth request record by its request ID.
func (s *SiaService) DeleteAuthRequest(ctx context.Context, requestID string) error {
	ctx, span := core.TraceMethod(ctx, "SiaService.DeleteAuthRequest")
	defer span.End()

	return db.RetryableComponentTransaction(s, ctx, func(tx *gorm.DB) *gorm.DB {
		return tx.Where("request_id = ?", requestID).Delete(&siaDB.AuthRequest{})
	})
}

// CleanupExpiredAuthRequests deletes all expired auth request records.
func (s *SiaService) CleanupExpiredAuthRequests(ctx context.Context) error {
	ctx, span := core.TraceMethod(ctx, "SiaService.CleanupExpiredAuthRequests")
	defer span.End()

	return db.RetryableComponentTransaction(s, ctx, func(tx *gorm.DB) *gorm.DB {
		return tx.Where("created_at < ?", time.Now().Add(-internal.AuthRequestTTL)).Delete(&siaDB.AuthRequest{})
	})
}

func (s *SiaService) Stop() error {
	return nil
}

func (s *SiaService) AdminClient() pluginCore.AdminClient {
	return s.adminClient
}

func (s *SiaService) RegisterAppAccount(ctx context.Context, siaAccountID uint, accountKey types.PublicKey) (*siaDB.SiaAppAccount, error) {
	ctx, span := core.TraceMethod(ctx, "SiaService.RegisterAppAccount")
	defer span.End()

	appAccount := &siaDB.SiaAppAccount{
		SiaAccountID: siaAccountID,
		AccountKey:   siaDB.DBAccountKeyFromPublicKey(accountKey),
	}

	err := db.RetryableComponentTransaction(s, ctx, func(tx *gorm.DB) *gorm.DB {
		return tx.Clauses(clause.OnConflict{
			Columns:   []clause.Column{{Name: "account_key"}},
			DoNothing: true,
		}).Create(appAccount)
	})
	if err != nil {
		return nil, err
	}

	if appAccount.ID == 0 {
		return s.GetAppAccountByKey(ctx, accountKey)
	}

	return appAccount, nil
}

func (s *SiaService) GetAppAccountByKey(ctx context.Context, accountKey types.PublicKey) (*siaDB.SiaAppAccount, error) {
	ctx, span := core.TraceMethod(ctx, "SiaService.GetAppAccountByKey")
	defer span.End()

	var appAccount siaDB.SiaAppAccount
	err := db.RetryableComponentTransaction(s, ctx, func(tx *gorm.DB) *gorm.DB {
		return tx.Where("account_key = ?", siaDB.DBAccountKeyFromPublicKey(accountKey)).First(&appAccount)
	})
	if err != nil {
		return nil, err
	}
	return &appAccount, nil
}

func (s *SiaService) ListAppAccounts(ctx context.Context, siaAccountID uint) ([]siaDB.SiaAppAccount, error) {
	ctx, span := core.TraceMethod(ctx, "SiaService.ListAppAccounts")
	defer span.End()

	var appAccounts []siaDB.SiaAppAccount
	err := db.RetryableComponentTransaction(s, ctx, func(tx *gorm.DB) *gorm.DB {
		return tx.Where("sia_account_id = ?", siaAccountID).Find(&appAccounts)
	})
	return appAccounts, err
}

func (s *SiaService) DeleteAppAccountsBySiaAccountID(ctx context.Context, siaAccountID uint) error {
	ctx, span := core.TraceMethod(ctx, "SiaService.DeleteAppAccountsBySiaAccountID")
	defer span.End()

	return db.RetryableComponentTransaction(s, ctx, func(tx *gorm.DB) *gorm.DB {
		return tx.Where("sia_account_id = ?", siaAccountID).Delete(&siaDB.SiaAppAccount{})
	})
}

// DeleteAppAccount deletes a single app account by its ed25519 public key,
// verifying it belongs to the given Sia account. It calls the admin client to
// remove the account on the indexd side, then removes the local DB record.
func (s *SiaService) DeleteAppAccount(ctx context.Context, siaAccountID uint, accountKey types.PublicKey) error {
	ctx, span := core.TraceMethod(ctx, "SiaService.DeleteAppAccount")
	defer span.End()

	// 1. Find the app account by public key, verifying ownership
	var appAccount siaDB.SiaAppAccount
	err := db.RetryableComponentTransaction(s, ctx, func(tx *gorm.DB) *gorm.DB {
		return tx.Where("account_key = ? AND sia_account_id = ?", accountKey[:], siaAccountID).
			First(&appAccount)
	})
	if err != nil {
		return fmt.Errorf("failed to find app account: %w", err)
	}

	// 2. Delete the account on the admin side
	if s.adminClient == nil {
		return errors.New("admin client not configured")
	}

	protoAccount := rhp.Account(accountKey)
	if err := s.adminClient.DeleteAccount(ctx, protoAccount); err != nil {
		return fmt.Errorf("failed to delete indexd account: %w", err)
	}

	// 3. Drop the app's local records and release what only it pinned
	return s.deleteAppAccountLocal(ctx, appAccount)
}

// objectLookupChunk bounds the object IDs bound into one lookup, staying under
// common SQL parameter limits. A variable so tests can shrink it.
var objectLookupChunk = 500

// deleteAppAccountLocal removes an app account's local objects, slabs and
// account row, then releases the user's pins for slabs and objects that no
// remaining app account of the same Sia account tracks. indexd keeps a slab
// pinned while any other account references it, so only the untracked ones
// lose their pin.
//
// The deletes and the "what is left" reads run in one transaction: deciding
// after our own rows are gone is what makes two concurrent app deletions
// release the pin, and a failure rolls the whole step back so a retry still
// finds the app account.
func (s *SiaService) deleteAppAccountLocal(ctx context.Context, appAccount siaDB.SiaAppAccount) error {
	ctx, span := core.TraceMethod(ctx, "SiaService.deleteAppAccountLocal")
	defer span.End()

	// Resolve the user before anything is deleted; a failure afterwards could
	// not be retried, because the app account would no longer be found.
	account, err := s.GetAccountByID(ctx, appAccount.SiaAccountID)
	if err != nil {
		return fmt.Errorf("failed to get sia account: %w", err)
	}

	var releaseSlabs, releaseObjects []string

	err = db.RetryableComponentTransaction(s, ctx, func(tx *gorm.DB) *gorm.DB {
		// The retry wrapper may run this closure again; a failed attempt must
		// not carry releases over into the next one.
		releaseSlabs, releaseObjects = nil, nil

		var slabs []siaDB.SiaSlab
		if err := tx.Where("sia_app_account_id = ?", appAccount.ID).Find(&slabs).Error; err != nil {
			tx.AddError(err)
			return tx
		}
		slabIDs := make([]string, 0, len(slabs))
		for _, slab := range slabs {
			slabIDs = append(slabIDs, slab.SlabID)
		}

		var objectIDs []string
		if err := tx.Model(&siaDB.SiaObject{}).
			Where("sia_app_account_id = ?", appAccount.ID).
			Pluck("object_id", &objectIDs).Error; err != nil {
			tx.AddError(err)
			return tx
		}

		// indexd dropped this app's objects with the account; do the same
		// locally so they cannot keep slabs looking referenced.
		objectRowIDs := tx.WithContext(ctx).Model(&siaDB.SiaObject{}).
			Select("id").
			Where("sia_app_account_id = ?", appAccount.ID)

		if err := tx.Where("sia_object_id IN (?)", objectRowIDs).Delete(&siaDB.SiaObjectSlab{}).Error; err != nil {
			tx.AddError(err)
			return tx
		}
		if err := tx.Where("sia_app_account_id = ?", appAccount.ID).Delete(&siaDB.SiaObject{}).Error; err != nil {
			tx.AddError(err)
			return tx
		}
		if err := tx.Where("sia_app_account_id = ?", appAccount.ID).Delete(&siaDB.SiaSlab{}).Error; err != nil {
			tx.AddError(err)
			return tx
		}
		if err := tx.Where("id = ? AND sia_account_id = ?", appAccount.ID, appAccount.SiaAccountID).
			Delete(&siaDB.SiaAppAccount{}).Error; err != nil {
			tx.AddError(err)
			return tx
		}

		// With this app's rows gone, anything still live belongs to another app
		// of the same Sia account and must keep its pin.
		// Both ID lists are chunked to stay under the SQL bind limit.
		trackedSlabs := make(map[string]bool)
		for begin := 0; begin < len(slabIDs); begin += objectLookupChunk {
			stop := begin + objectLookupChunk
			if stop > len(slabIDs) {
				stop = len(slabIDs)
			}

			var liveSlabIDs []string
			if err := tx.WithContext(ctx).Model(&siaDB.SiaSlab{}).
				Joins("JOIN sia_app_accounts ON sia_app_accounts.id = sia_slabs.sia_app_account_id").
				Where("sia_app_accounts.sia_account_id = ? AND sia_app_accounts.deleted_at IS NULL", appAccount.SiaAccountID).
				Where("sia_slabs.slab_id IN ?", slabIDs[begin:stop]).
				Distinct().
				Pluck("sia_slabs.slab_id", &liveSlabIDs).Error; err != nil {
				tx.AddError(err)
				return tx
			}
			for _, liveSlabID := range liveSlabIDs {
				trackedSlabs[liveSlabID] = true
			}
		}

		for _, slabID := range slabIDs {
			if !trackedSlabs[slabID] {
				releaseSlabs = append(releaseSlabs, slabID)
			}
		}

		trackedObjects := make(map[string]bool)
		for begin := 0; begin < len(objectIDs); begin += objectLookupChunk {
			stop := begin + objectLookupChunk
			if stop > len(objectIDs) {
				stop = len(objectIDs)
			}

			var liveObjectIDs []string
			if err := tx.WithContext(ctx).Model(&siaDB.SiaObject{}).
				Joins("JOIN sia_app_accounts ON sia_app_accounts.id = sia_objects.sia_app_account_id").
				Where("sia_app_accounts.sia_account_id = ? AND sia_app_accounts.deleted_at IS NULL", appAccount.SiaAccountID).
				Where("sia_objects.object_id IN ?", objectIDs[begin:stop]).
				Distinct().
				Pluck("sia_objects.object_id", &liveObjectIDs).Error; err != nil {
				tx.AddError(err)
				return tx
			}
			for _, liveObjectID := range liveObjectIDs {
				trackedObjects[liveObjectID] = true
			}
		}

		for _, objectID := range objectIDs {
			if !trackedObjects[objectID] {
				releaseObjects = append(releaseObjects, objectID)
			}
		}

		return tx
	})
	if err != nil {
		return fmt.Errorf("failed to delete app account records: %w", err)
	}

	for _, slabID := range releaseSlabs {
		storageHash, err := internal.NewSiaHash(slabID)
		if err != nil {
			s.Logger().Error("invalid slab ID hash", zap.String("slabID", slabID), zap.Error(err))
			continue
		}
		s.releaseUserPinAndUpload(ctx, account.UserID, storageHash, slabID)
	}

	// The app's object pins are virtual per-user rows created by the object
	// handler; drop them too, otherwise the user keeps ghost pins and uploads.
	for _, objectID := range releaseObjects {
		storageHash, err := internal.NewSiaHash(objectID)
		if err != nil {
			s.Logger().Error("invalid object ID hash", zap.String("objectID", objectID), zap.Error(err))
			continue
		}
		s.releaseUserPinAndUpload(ctx, account.UserID, storageHash, objectID)
	}

	return nil
}

// releaseUserPinAndUpload deletes the user's pin for ref and emits the unpinned
// event, then deletes the upload once no pin of any user still references it.
func (s *SiaService) releaseUserPinAndUpload(ctx context.Context, userID uint, storageHash core.StorageHash, ref string) {
	pinSvc := core.GetService[core.PinService](s.Context(), core.PIN_SERVICE)
	uploadSvc := core.GetService[core.UploadService](s.Context(), core.UPLOAD_SERVICE)

	pins, err := pinSvc.GetAllPinsByHash(ctx, storageHash)
	if err != nil {
		s.Logger().Error("failed to get pins by hash", zap.String("ref", ref), zap.Error(err))
		return
	}

	remaining := 0
	for _, pin := range pins {
		if pin.UserID != userID {
			remaining++
			continue
		}
		if err := pinSvc.DeletePin(ctx, pin.ID); err != nil {
			// The pin may still exist, so its upload must stay too.
			remaining++
			s.Logger().Error("failed to delete pin", zap.Uint("pinID", pin.ID), zap.Error(err))
			continue
		}
		// Virtual object pins carry a zero-byte upload, so emitting for them
		// records a no-op storage change. Skip them like the API path does.
		upload, err := uploadSvc.GetUploadByID(ctx, pin.UploadID)
		if err == nil && upload != nil && upload.Size == 0 {
			continue
		}
		quota.EmitStorageObjectUnpinned(ctx, s.Context(), pin, "")
	}

	if remaining > 0 {
		return
	}

	if err := uploadSvc.DeleteUpload(ctx, storageHash); err != nil && !errors.Is(err, gorm.ErrRecordNotFound) {
		s.Logger().Error("failed to delete upload", zap.String("ref", ref), zap.Error(err))
	}
}

func (s *SiaService) RegisterAccount(ctx context.Context, userID uint) (*siaDB.SiaAccount, error) {
	ctx, span := core.TraceMethod(ctx, "SiaService.RegisterAccount")
	defer span.End()

	timer := prometheus.NewTimer(RegisterAccountDuration.WithLabelValues())
	defer timer.ObserveDuration()

	account := &siaDB.SiaAccount{
		UserID: userID,
	}

	err := db.RetryableComponentTransaction(s, ctx, func(tx *gorm.DB) *gorm.DB {
		return tx.Clauses(clause.OnConflict{
			Columns:   []clause.Column{{Name: "user_id"}},
			DoNothing: true,
		}).Create(account)
	})
	if err != nil {
		RegisterAccountTotal.WithLabelValues(LabelStatusError).Inc()
		return nil, err
	}

	isNew := account.ID != 0

	account, err = s.GetAccount(ctx, userID)
	if err != nil {
		RegisterAccountTotal.WithLabelValues(LabelStatusError).Inc()
		return nil, err
	}

	if isNew {
		core.Fire(s.Context(), events.EVENT_SIA_ACCOUNT_REGISTERED,
			events.NewSiaAccountRegisteredEvent(ctx, account))
	}

	RegisterAccountTotal.WithLabelValues(LabelStatusSuccess).Inc()
	return account, nil
}

func (s *SiaService) GetAccount(ctx context.Context, userID uint) (*siaDB.SiaAccount, error) {
	ctx, span := core.TraceMethod(ctx, "SiaService.GetAccount")
	defer span.End()

	return core.MetricTrackResult(
		GetAccountDuration.WithLabelValues(),
		GetAccountTotal.WithLabelValues(LabelStatusError),
		func() (*siaDB.SiaAccount, error) {
			var account siaDB.SiaAccount
			err := db.RetryableComponentTransaction(s, ctx, func(tx *gorm.DB) *gorm.DB {
				return tx.Where("user_id = ?", userID).First(&account)
			})
			if err != nil {
				return nil, err
			}
			return &account, nil
		},
	)
}

func (s *SiaService) GetAccountByID(ctx context.Context, id uint) (*siaDB.SiaAccount, error) {
	ctx, span := core.TraceMethod(ctx, "SiaService.GetAccountByID")
	defer span.End()

	var account siaDB.SiaAccount
	err := db.RetryableComponentTransaction(s, ctx, func(tx *gorm.DB) *gorm.DB {
		return tx.First(&account, id)
	})
	if err != nil {
		return nil, err
	}
	return &account, nil
}

func (s *SiaService) GetAccountByQuotaKey(ctx context.Context, quotaKey string) (*siaDB.SiaAccount, error) {
	ctx, span := core.TraceMethod(ctx, "SiaService.GetAccountByQuotaKey")
	defer span.End()

	var account siaDB.SiaAccount
	err := db.RetryableComponentTransaction(s, ctx, func(tx *gorm.DB) *gorm.DB {
		return tx.Where("quota_key = ?", quotaKey).First(&account)
	})
	if err != nil {
		return nil, err
	}
	return &account, nil
}

func (s *SiaService) AccountExists(ctx context.Context, userID uint) (bool, error) {
	ctx, span := core.TraceMethod(ctx, "SiaService.AccountExists")
	defer span.End()

	return core.MetricTrackResult(
		AccountExistsDuration.WithLabelValues(),
		AccountExistsTotal.WithLabelValues(LabelStatusError),
		func() (bool, error) {
			var count int64
			err := db.RetryableComponentTransaction(s, ctx, func(tx *gorm.DB) *gorm.DB {
				return tx.Model(&siaDB.SiaAccount{}).Where("user_id = ?", userID).Count(&count)
			})
			return count > 0, err
		},
	)
}

func (s *SiaService) DeleteAccount(ctx context.Context, userID uint) error {
	ctx, span := core.TraceMethod(ctx, "SiaService.DeleteAccount")
	defer span.End()

	return core.MetricTrack(
		DeleteAccountDuration.WithLabelValues(),
		DeleteAccountTotal.WithLabelValues(LabelStatusError),
		func() error {
			if s.adminClient == nil {
				return errors.New("admin client not configured")
			}

			account, err := s.GetAccount(ctx, userID)
			if err != nil {
				return fmt.Errorf("failed to get sia account: %w", err)
			}

			appAccounts, err := s.ListAppAccounts(ctx, account.ID)
			if err != nil {
				return fmt.Errorf("failed to list app accounts: %w", err)
			}

			for _, appAccount := range appAccounts {
				protoAccount := rhp.Account(appAccount.AccountKey.PublicKey())
				if err := s.adminClient.DeleteAccount(ctx, protoAccount); err != nil {
					return fmt.Errorf("failed to delete indexd account: %w", err)
				}
			}

			if account.QuotaKey != "" {
				if err := s.adminClient.DeleteQuota(ctx, account.QuotaKey); err != nil {
					return fmt.Errorf("failed to delete quota: %w", err)
				}
			}

			if account.ConnectKey != "" {
				if err := s.adminClient.DeleteAppConnectKey(ctx, account.ConnectKey); err != nil {
					return fmt.Errorf("failed to delete app connect key: %w", err)
				}
			}

			if err := s.DeleteAppAccountsBySiaAccountID(ctx, account.ID); err != nil {
				return fmt.Errorf("failed to delete app account records: %w", err)
			}

			if err := db.RetryableComponentTransaction(s, ctx, func(tx *gorm.DB) *gorm.DB {
				return tx.Delete(account)
			}); err != nil {
				return fmt.Errorf("failed to delete sia account record: %w", err)
			}

			s.mu.Delete(userID)

			return nil
		},
	)
}

func (s *SiaService) GetFundingCursor(ctx context.Context) (*siaDB.FundingCursor, error) {
	ctx, span := core.TraceMethod(ctx, "SiaService.GetFundingCursor")
	defer span.End()

	return core.MetricTrackResult(
		GetFundingCursorDuration.WithLabelValues(),
		GetFundingCursorTotal.WithLabelValues(LabelStatusError),
		func() (*siaDB.FundingCursor, error) {
			var cursor siaDB.FundingCursor
			err := db.RetryableComponentTransaction(s, ctx, func(tx *gorm.DB) *gorm.DB {
				return tx.Where("id = ?", 1).First(&cursor)
			})
			if err != nil {
				return nil, err
			}
			return &cursor, nil
		},
	)
}

func (s *SiaService) UpdateFundingCursor(ctx context.Context, cursor *siaDB.FundingCursor) error {
	ctx, span := core.TraceMethod(ctx, "SiaService.UpdateFundingCursor")
	defer span.End()

	return core.MetricTrack(
		UpdateFundingCursorDuration.WithLabelValues(),
		UpdateFundingCursorTotal.WithLabelValues(LabelStatusError),
		func() error {
			return db.RetryableComponentTransaction(s, ctx, func(tx *gorm.DB) *gorm.DB {
				return tx.Save(cursor)
			})
		},
	)
}

func (s *SiaService) ListProvisionedAccounts(ctx context.Context) ([]siaDB.SiaAccount, error) {
	ctx, span := core.TraceMethod(ctx, "SiaService.ListProvisionedAccounts")
	defer span.End()

	return core.MetricTrackResult(
		ListProvisionedAccountsDuration.WithLabelValues(),
		ListProvisionedAccountsTotal.WithLabelValues(LabelStatusError),
		func() ([]siaDB.SiaAccount, error) {
			var accounts []siaDB.SiaAccount
			err := db.RetryableComponentTransaction(s, ctx, func(tx *gorm.DB) *gorm.DB {
				return tx.Where("quota_key != ?", "").Find(&accounts)
			})
			return accounts, err
		},
	)
}

func (s *SiaService) UpdateFundTargetBytes(ctx context.Context, userID uint, fundTargetBytes uint64) error {
	ctx, span := core.TraceMethod(ctx, "SiaService.UpdateFundTargetBytes")
	defer span.End()

	return core.MetricTrack(
		UpdateFundTargetBytesDuration.WithLabelValues(),
		UpdateFundTargetBytesTotal.WithLabelValues(LabelStatusError),
		func() error {
			if s.adminClient == nil {
				return errors.New("admin client not configured")
			}

			// Per-user lock to prevent TOCTOU race between Quota read and PutQuota write
			mu, _ := s.mu.LoadOrStore(userID, &sync.Mutex{})
			userMu := mu.(*sync.Mutex)
			userMu.Lock()
			defer userMu.Unlock()

			account, err := s.GetAccount(ctx, userID)
			if err != nil {
				return fmt.Errorf("failed to get sia account: %w", err)
			}

			if account.QuotaKey == "" {
				return nil
			}

			// Read existing quota to preserve all fields (PutQuota is full replace)
			existingQuota, err := s.adminClient.Quota(ctx, account.QuotaKey)
			if err != nil {
				return fmt.Errorf("failed to read existing quota: %w", err)
			}

			// Keep existing quotas within the wasm SDK's safe integer range.
			// Older accounts were provisioned with a limit above it and would
			// make the SDK's account() throw until sia-sdk-rs#546 is GA.
			maxPinnedData := min(existingQuota.MaxPinnedData, internal.MaxPinnedDataSafeForJS)
			if fundTargetBytes != existingQuota.FundTargetBytes || maxPinnedData != existingQuota.MaxPinnedData {
				quotaReq := accounts.PutQuotaRequest{
					Description:     existingQuota.Description,
					FundTargetBytes: &fundTargetBytes,
					MaxPinnedData:   maxPinnedData,
					TotalUses:       existingQuota.TotalUses,
				}

				if err := s.adminClient.PutQuota(ctx, account.QuotaKey, quotaReq); err != nil {
					return fmt.Errorf("failed to update indexd quota fundTargetBytes: %w", err)
				}
			}

			// Reconcile the local row even when indexd already matches; the
			// connect check reads this value.
			if account.FundTargetBytes != fundTargetBytes {
				account.FundTargetBytes = fundTargetBytes
				if err := db.RetryableComponentTransaction(s, ctx, func(tx *gorm.DB) *gorm.DB {
					return tx.Save(account)
				}); err != nil {
					return fmt.Errorf("failed to update sia account fund target: %w", err)
				}
			}

			return nil
		},
	)
}

func (s *SiaService) RegisterSlab(ctx context.Context, siaAppAccountID uint, slabID string) error {
	ctx, span := core.TraceMethod(ctx, "SiaService.RegisterSlab")
	defer span.End()

	slab := &siaDB.SiaSlab{
		SiaAppAccountID: siaAppAccountID,
		SlabID:          slabID,
	}

	return db.RetryableComponentTransaction(s, ctx, func(tx *gorm.DB) *gorm.DB {
		// Slab rows are soft deleted, so a plain insert would collide with the
		// deleted row and silently leave the slab untracked. Revive it instead,
		// and refresh its age the way indexd's PinSlabs upsert does.
		return tx.Clauses(clause.OnConflict{
			Columns: []clause.Column{{Name: "sia_app_account_id"}, {Name: "slab_id"}},
			DoUpdates: clause.Assignments(map[string]interface{}{
				"updated_at": time.Now(),
				"deleted_at": nil,
			}),
		}).Create(slab)
	})
}

func (s *SiaService) DeleteSlab(ctx context.Context, siaAppAccountID uint, slabID string) error {
	ctx, span := core.TraceMethod(ctx, "SiaService.DeleteSlab")
	defer span.End()

	return db.RetryableComponentTransaction(s, ctx, func(tx *gorm.DB) *gorm.DB {
		return tx.Where("sia_app_account_id = ? AND slab_id = ?", siaAppAccountID, slabID).Delete(&siaDB.SiaSlab{})
	})
}

func (s *SiaService) ListSlabsByAppAccount(ctx context.Context, siaAppAccountID uint) ([]siaDB.SiaSlab, error) {
	ctx, span := core.TraceMethod(ctx, "SiaService.ListSlabsByAppAccount")
	defer span.End()

	var slabs []siaDB.SiaSlab
	err := db.RetryableComponentTransaction(s, ctx, func(tx *gorm.DB) *gorm.DB {
		return tx.Where("sia_app_account_id = ?", siaAppAccountID).Find(&slabs)
	})
	return slabs, err
}

// RetireSlab soft deletes this app account's slab row and reports whether any
// other app account of the user still tracks the slab. Both happen in one
// transaction: a Portal pin belongs to a user while an indexd pin belongs to an
// app key, and a pin by another app that lands between the delete and the count
// would otherwise be missed, releasing the user's pin while that app still
// stores the data.
func (s *SiaService) RetireSlab(ctx context.Context, userID uint, siaAppAccountID uint, slabID string) (bool, error) {
	ctx, span := core.TraceMethod(ctx, "SiaService.RetireSlab")
	defer span.End()

	var stillTracked bool
	err := db.RetryableComponentTransaction(s, ctx, func(tx *gorm.DB) *gorm.DB {
		// The retry wrapper may run this closure again; a failed attempt must
		// not carry its answer into the next one.
		stillTracked = false

		if err := tx.WithContext(ctx).
			Where("sia_app_account_id = ? AND slab_id = ?", siaAppAccountID, slabID).
			Delete(&siaDB.SiaSlab{}).Error; err != nil {
			tx.AddError(err)
			return tx
		}

		tracked, err := slabTrackedByOtherApps(ctx, tx, userID, slabID)
		if err != nil {
			tx.AddError(err)
			return tx
		}
		stillTracked = tracked
		return tx
	})
	if err != nil {
		return false, fmt.Errorf("failed to retire slab: %w", err)
	}

	return stillTracked, nil
}

// RetireSlabIfUnreferenced soft deletes this app account's slab row only while
// no live object edge of that account still references it, and reports whether
// any other app account of the user still tracks the slab.
//
// Unlike RetireSlab, the reference check runs inside the delete statement. A
// caller that decided the slab was unreferenced in an earlier read could
// otherwise retire a slab that a concurrent object registration brought back
// between that read and this delete, and release a pin the new object uses. A
// slab that is still referenced counts as tracked, so the caller keeps the pin.
func (s *SiaService) RetireSlabIfUnreferenced(ctx context.Context, userID uint, siaAppAccountID uint, slabID string) (bool, error) {
	ctx, span := core.TraceMethod(ctx, "SiaService.RetireSlabIfUnreferenced")
	defer span.End()

	// Keeping the pin is the safe answer whenever the outcome is uncertain,
	// including the slab row being gone already.
	stillTracked := true
	err := db.RetryableComponentTransaction(s, ctx, func(tx *gorm.DB) *gorm.DB {
		// Every attempt starts from the safe answer, so a failed attempt cannot
		// hand a stale "untracked" to the one that commits.
		stillTracked = true

		res := tx.WithContext(ctx).
			Where("sia_app_account_id = ? AND slab_id = ?", siaAppAccountID, slabID).
			Where(slabHasNoObjectRefs).
			Delete(&siaDB.SiaSlab{})
		if res.Error != nil {
			tx.AddError(res.Error)
			return tx
		}
		if res.RowsAffected == 0 {
			// Still referenced by this account's objects, or already retired.
			return tx
		}

		tracked, err := slabTrackedByOtherApps(ctx, tx, userID, slabID)
		if err != nil {
			tx.AddError(err)
			return tx
		}
		stillTracked = tracked
		return tx
	})
	if err != nil {
		return false, fmt.Errorf("failed to retire slab: %w", err)
	}

	return stillTracked, nil
}

// slabTrackedByOtherApps reports whether any other live app account of the same
// user still has a live slab row for slabID. It must run after the caller's own
// row is gone, otherwise it would count itself.
func slabTrackedByOtherApps(ctx context.Context, tx *gorm.DB, userID uint, slabID string) (bool, error) {
	var count int64
	err := tx.WithContext(ctx).Model(&siaDB.SiaSlab{}).
		Joins("JOIN sia_app_accounts ON sia_app_accounts.id = sia_slabs.sia_app_account_id").
		Joins("JOIN sia_accounts ON sia_accounts.id = sia_app_accounts.sia_account_id").
		Where("sia_accounts.user_id = ?", userID).
		Where("sia_app_accounts.deleted_at IS NULL").
		Where("sia_slabs.slab_id = ?", slabID).
		Count(&count).Error
	if err != nil {
		return false, err
	}
	return count > 0, nil
}

func (s *SiaService) DeleteSlabsByAppAccount(ctx context.Context, siaAppAccountID uint) error {
	ctx, span := core.TraceMethod(ctx, "SiaService.DeleteSlabsByAppAccount")
	defer span.End()

	return db.RetryableComponentTransaction(s, ctx, func(tx *gorm.DB) *gorm.DB {
		return tx.Where("sia_app_account_id = ?", siaAppAccountID).Delete(&siaDB.SiaSlab{})
	})
}

// RegisterObject registers an object with its slab relationships (idempotent)
func (s *SiaService) RegisterObject(ctx context.Context, siaAppAccountID uint, objectID string, slabIDs []string) error {
	ctx, span := core.TraceMethod(ctx, "SiaService.RegisterObject")
	defer span.End()

	return db.RetryableComponentTransaction(s, ctx, func(tx *gorm.DB) *gorm.DB {
		// Create/update object record, reviving a soft-deleted one: the composite
		// key is unique, so a plain insert would collide with the tombstone left
		// by DeleteObject and the object would lose its slab edges.
		siaObject, _, err := findOrRepairObject(ctx, tx, siaAppAccountID, objectID)
		if err != nil {
			tx.AddError(err)
			return tx
		}

		// Resolve slab IDs to SiaSlab records and create join entries
		for _, slabID := range slabIDs {
			slab, repaired, err := findOrRepairSlab(ctx, tx, siaAppAccountID, slabID)
			if err != nil {
				tx.AddError(err)
				return tx
			}
			if repaired {
				s.Logger().Warn("registered missing slab row for object",
					zap.String("objectID", objectID),
					zap.String("slabID", slabID),
					zap.Uint("appAccountID", siaAppAccountID))
			}

			// Create the join record, reviving it if an earlier delete left a
			// soft-deleted row for the same pair.
			if err := tx.WithContext(ctx).Clauses(clause.OnConflict{
				Columns: []clause.Column{{Name: "sia_object_id"}, {Name: "sia_slab_id"}},
				DoUpdates: clause.Assignments(map[string]interface{}{
					"updated_at": time.Now(),
					"deleted_at": nil,
				}),
			}).Create(&siaDB.SiaObjectSlab{
				SiaObjectID: siaObject.ID,
				SiaSlabID:   slab.ID,
			}).Error; err != nil {
				tx.AddError(err)
				return tx
			}
		}

		return tx
	})
}

// DeleteObjectAndReleaseSlabs deletes an object's local mirror rows and retires
// the slabs it was the last reference to for this app account, releasing the
// user's pins for slabs no other app account of the same user still tracks.
// It mirrors indexd's DELETE /objects/:key, which deletes the object's slab
// edges and unpins every slab they were the last reference to.
func (s *SiaService) DeleteObjectAndReleaseSlabs(ctx context.Context, userID, siaAppAccountID uint, objectID string) error {
	ctx, span := core.TraceMethod(ctx, "SiaService.DeleteObjectAndReleaseSlabs")
	defer span.End()

	var candidates []string
	var missing bool

	err := db.RetryableComponentTransaction(s, ctx, func(tx *gorm.DB) *gorm.DB {
		// The retry wrapper may run this closure again; a failed attempt must
		// not carry candidates over into the next one.
		candidates, missing = nil, false

		var siaObject siaDB.SiaObject
		err := tx.WithContext(ctx).
			Where("sia_app_account_id = ? AND object_id = ? AND deleted_at IS NULL", siaAppAccountID, objectID).
			First(&siaObject).Error
		if err != nil {
			if errors.Is(err, gorm.ErrRecordNotFound) {
				missing = true
				return tx
			}
			tx.AddError(err)
			return tx
		}

		// The slabs this object referenced while it was live. Another object
		// of the same app may share them; that is checked after the delete.
		var slabIDs []string
		if err := tx.WithContext(ctx).Model(&siaDB.SiaSlab{}).
			Joins("JOIN sia_object_slabs ON sia_object_slabs.sia_slab_id = sia_slabs.id").
			Where("sia_object_slabs.sia_object_id = ? AND sia_object_slabs.deleted_at IS NULL", siaObject.ID).
			Where("sia_slabs.deleted_at IS NULL").
			Distinct().
			Pluck("sia_slabs.slab_id", &slabIDs).Error; err != nil {
			tx.AddError(err)
			return tx
		}

		// Drop the object the same way DeleteObject does, then decide which of
		// its slabs nothing else of this app key references any more.
		if err := tx.WithContext(ctx).Where("sia_object_id = ?", siaObject.ID).Delete(&siaDB.SiaObjectSlab{}).Error; err != nil {
			tx.AddError(err)
			return tx
		}
		if err := tx.WithContext(ctx).Delete(&siaObject).Error; err != nil {
			tx.AddError(err)
			return tx
		}

		if len(slabIDs) == 0 {
			return tx
		}

		var stillReferenced []string
		if err := tx.WithContext(ctx).Model(&siaDB.SiaSlab{}).
			Joins("JOIN sia_object_slabs ON sia_object_slabs.sia_slab_id = sia_slabs.id").
			Where("sia_slabs.sia_app_account_id = ?", siaAppAccountID).
			Where("sia_slabs.slab_id IN ?", slabIDs).
			Where("sia_slabs.deleted_at IS NULL").
			Where("sia_object_slabs.deleted_at IS NULL").
			Distinct().
			Pluck("sia_slabs.slab_id", &stillReferenced).Error; err != nil {
			tx.AddError(err)
			return tx
		}

		referenced := make(map[string]bool, len(stillReferenced))
		for _, slabID := range stillReferenced {
			referenced[slabID] = true
		}
		for _, slabID := range slabIDs {
			if !referenced[slabID] {
				candidates = append(candidates, slabID)
			}
		}

		return tx
	})
	if err != nil {
		return fmt.Errorf("failed to delete object records: %w", err)
	}

	if missing {
		// indexd already unpinned this object's slabs, but our mirror never saw
		// the object, so there is no edge to tell us which slabs those were.
		// Guessing could free data another object still references.
		s.Logger().Warn("deleted object has no local mirror row; leaving slabs alone",
			zap.String("objectID", objectID),
			zap.Uint("appAccountID", siaAppAccountID))
		return nil
	}

	for _, slabID := range candidates {
		// Retire the app key's slab row and learn whether the user's other
		// apps still track it. indexd unpins per app key, the Portal pin
		// belongs to the user, so only untracked slabs lose their pin.
		stillTracked, err := s.RetireSlabIfUnreferenced(ctx, userID, siaAppAccountID, slabID)
		if err != nil {
			// Keep the pin when the refcount is unknown: releasing usage while
			// the data may still be stored under-reports the user.
			s.Logger().Error("failed to retire slab after object delete; keeping pin",
				zap.String("slabID", slabID),
				zap.String("objectID", objectID),
				zap.Uint("userID", userID), zap.Error(err))
			continue
		}
		if stillTracked {
			continue
		}

		storageHash, err := internal.NewSiaHash(slabID)
		if err != nil {
			s.Logger().Error("invalid slab ID hash", zap.String("slabID", slabID), zap.Error(err))
			continue
		}
		s.releaseUserPinAndUpload(ctx, userID, storageHash, slabID)
	}

	return nil
}

// findOrRepairObject returns the app account's live object row for objectID,
// reviving a soft-deleted row or creating one. RegisterObject runs after every
// successful pin, so an object that was deleted and pinned again must come back
// instead of colliding with its tombstone.
func findOrRepairObject(ctx context.Context, tx *gorm.DB, siaAppAccountID uint, objectID string) (*siaDB.SiaObject, bool, error) {
	var siaObject siaDB.SiaObject
	err := tx.WithContext(ctx).
		Where("sia_app_account_id = ? AND object_id = ? AND deleted_at IS NULL", siaAppAccountID, objectID).
		First(&siaObject).Error
	if err == nil {
		return &siaObject, false, nil
	}
	if !errors.Is(err, gorm.ErrRecordNotFound) {
		return nil, false, err
	}

	if err := tx.WithContext(ctx).Clauses(clause.OnConflict{
		Columns: []clause.Column{{Name: "sia_app_account_id"}, {Name: "object_id"}},
		DoUpdates: clause.Assignments(map[string]interface{}{
			"updated_at": time.Now(),
			"deleted_at": nil,
		}),
	}).Create(&siaDB.SiaObject{
		SiaAppAccountID: siaAppAccountID,
		ObjectID:        objectID,
	}).Error; err != nil {
		return nil, false, err
	}

	if err := tx.WithContext(ctx).
		Where("sia_app_account_id = ? AND object_id = ? AND deleted_at IS NULL", siaAppAccountID, objectID).
		First(&siaObject).Error; err != nil {
		return nil, false, err
	}
	return &siaObject, true, nil
}

// findOrRepairSlab returns the app account's live slab row for slabID, creating
// it when the mirror has no live row. indexd only accepts objects that reference
// slabs the app pins, so a missing row means the mirror is behind, not that the
// edge is bogus. The row is repaired because dropping the edge would let a later
// unpin free data this object still references.
func findOrRepairSlab(ctx context.Context, tx *gorm.DB, siaAppAccountID uint, slabID string) (*siaDB.SiaSlab, bool, error) {
	var slab siaDB.SiaSlab
	err := tx.WithContext(ctx).Where("sia_app_account_id = ? AND slab_id = ? AND deleted_at IS NULL", siaAppAccountID, slabID).First(&slab).Error
	if err == nil {
		return &slab, false, nil
	}
	if !errors.Is(err, gorm.ErrRecordNotFound) {
		return nil, false, err
	}

	if err := tx.WithContext(ctx).Clauses(clause.OnConflict{
		Columns: []clause.Column{{Name: "sia_app_account_id"}, {Name: "slab_id"}},
		DoUpdates: clause.Assignments(map[string]interface{}{
			"updated_at": time.Now(),
			"deleted_at": nil,
		}),
	}).Create(&siaDB.SiaSlab{
		SiaAppAccountID: siaAppAccountID,
		SlabID:          slabID,
	}).Error; err != nil {
		return nil, false, err
	}

	if err := tx.WithContext(ctx).Where("sia_app_account_id = ? AND slab_id = ? AND deleted_at IS NULL", siaAppAccountID, slabID).First(&slab).Error; err != nil {
		return nil, false, err
	}
	return &slab, true, nil
}

// DeleteObject deletes an object and its slab relationships for a given app account
func (s *SiaService) DeleteObject(ctx context.Context, siaAppAccountID uint, objectID string) error {
	ctx, span := core.TraceMethod(ctx, "SiaService.DeleteObject")
	defer span.End()

	return db.RetryableComponentTransaction(s, ctx, func(tx *gorm.DB) *gorm.DB {
		var siaObject siaDB.SiaObject
		if err := tx.Where("sia_app_account_id = ? AND object_id = ? AND deleted_at IS NULL", siaAppAccountID, objectID).First(&siaObject).Error; err != nil {
			// Object not found, nothing to delete
			return tx
		}

		// Cascade delete join records and object record
		tx.Where("sia_object_id = ?", siaObject.ID).Delete(&siaDB.SiaObjectSlab{})
		return tx.Delete(&siaObject)
	})
}

// FindOrphanedSlabs returns slabIDs of an account whose slab row no object row
// links to. Links are per account row, so a slab shared with another account
// still counts as orphaned for this one - but see PruneSlabsBefore, which then
// leaves the shared pins alone.
func (s *SiaService) FindOrphanedSlabs(ctx context.Context, siaAppAccountID uint) ([]string, error) {
	ctx, span := core.TraceMethod(ctx, "SiaService.FindOrphanedSlabs")
	defer span.End()

	return s.findSlabIDs(ctx, siaAppAccountID, nil)
}

// findPrunableSlabs returns the account's slabs that indexd's prune is allowed
// to unpin: no local object references them, and they have not been pinned
// (locally registered or refreshed) since before.
func (s *SiaService) findPrunableSlabs(ctx context.Context, siaAppAccountID uint, before time.Time) ([]string, error) {
	ctx, span := core.TraceMethod(ctx, "SiaService.findPrunableSlabs")
	defer span.End()

	return s.findSlabIDs(ctx, siaAppAccountID, &before)
}

// slabHasNoObjectRefs is the prunability predicate: no live object may
// reference the slab. It is correlated on the slab row rather than a NOT IN
// scan, so each check is an indexed lookup.
const slabHasNoObjectRefs = `NOT EXISTS (
	SELECT 1 FROM sia_object_slabs
	JOIN sia_objects ON sia_objects.id = sia_object_slabs.sia_object_id AND sia_objects.deleted_at IS NULL
	WHERE sia_object_slabs.sia_slab_id = sia_slabs.id AND sia_object_slabs.deleted_at IS NULL
)`

// deletePrunableSlab soft deletes the app account's slab row only while it is
// still prunable, applying the same predicate as the scan. It reports whether
// the row was deleted.
func (s *SiaService) deletePrunableSlab(ctx context.Context, siaAppAccountID uint, slabID string, before time.Time) (bool, error) {
	var deleted bool
	err := db.RetryableComponentTransaction(s, ctx, func(tx *gorm.DB) *gorm.DB {
		res := tx.
			Where("sia_app_account_id = ? AND slab_id = ?", siaAppAccountID, slabID).
			Where("updated_at < ?", before).
			Where(slabHasNoObjectRefs).
			Delete(&siaDB.SiaSlab{})
		deleted = res.RowsAffected > 0
		return res
	})
	if err != nil {
		return false, err
	}
	return deleted, nil
}

func (s *SiaService) findSlabIDs(ctx context.Context, siaAppAccountID uint, before *time.Time) ([]string, error) {
	var orphanedSlabs []siaDB.SiaSlab

	err := db.RetryableComponentTransaction(s, ctx, func(tx *gorm.DB) *gorm.DB {
		query := tx.
			Where("sia_slabs.sia_app_account_id = ? AND sia_slabs.deleted_at IS NULL", siaAppAccountID).
			Where(slabHasNoObjectRefs)
		if before != nil {
			query = query.Where("sia_slabs.updated_at < ?", *before)
		}
		return query.Find(&orphanedSlabs)
	})
	if err != nil {
		return nil, err
	}

	slabIDs := make([]string, len(orphanedSlabs))
	for i, slab := range orphanedSlabs {
		slabIDs[i] = slab.SlabID
	}
	return slabIDs, nil
}

// PruneSlabs reconciles local state after indexd pruned an account's slabs with
// its default cutoff. See PruneSlabsBefore.
func (s *SiaService) PruneSlabs(ctx context.Context, siaAppAccountID uint) error {
	ctx, span := core.TraceMethod(ctx, "SiaService.PruneSlabs")
	defer span.End()

	return s.PruneSlabsBefore(ctx, siaAppAccountID, time.Now().Add(-api.DefaultSlabPruneCutoff))
}

// PruneSlabsBefore mirrors indexd's POST /slabs/prune locally: indexd unpins
// slabs of the account that are older than before and that none of the
// account's objects reference, and leaves objects alone. So this drops local
// slab records only when they are older than before AND no local object
// references them, then releases pins/uploads only when no other app account
// still tracks the slab. Objects and their slab links are never deleted: they
// are the refcount data that makes orphan detection possible.
func (s *SiaService) PruneSlabsBefore(ctx context.Context, siaAppAccountID uint, before time.Time) error {
	ctx, span := core.TraceMethod(ctx, "SiaService.PruneSlabsBefore")
	defer span.End()

	prunableSlabIDs, err := s.findPrunableSlabs(ctx, siaAppAccountID, before)
	if err != nil {
		return fmt.Errorf("failed to find prunable slabs: %w", err)
	}
	if len(prunableSlabIDs) == 0 {
		return nil
	}

	// Get services for pin/upload cleanup
	pinSvc := core.GetService[core.PinService](s.Context(), core.PIN_SERVICE)
	uploadSvc := core.GetService[core.UploadService](s.Context(), core.UPLOAD_SERVICE)

	for _, slabID := range prunableSlabIDs {
		// 3a. Delete this app account's slab record, but only while it is still
		// prunable: a concurrent re-pin or object registration between the scan
		// and here wins, and then nothing is released.
		deleted, err := s.deletePrunableSlab(ctx, siaAppAccountID, slabID, before)
		if err != nil {
			s.Logger().Error("failed to delete slab record",
				zap.String("slabID", slabID),
				zap.Uint("appAccountID", siaAppAccountID),
				zap.Error(err))
			continue
		}
		if !deleted {
			s.Logger().Debug("slab was re-pinned or referenced before prune",
				zap.String("slabID", slabID),
				zap.Uint("appAccountID", siaAppAccountID))
			continue
		}

		// 3b. Does ANY other app account still track this slab? If so, indexd
		// kept the slab pinned for that account and only unlinked ours.
		var stillInUse bool
		err = db.RetryableComponentTransaction(s, ctx, func(tx *gorm.DB) *gorm.DB {
			var count int64
			result := tx.Model(&siaDB.SiaSlab{}).
				Where("slab_id = ? AND sia_app_account_id != ? AND deleted_at IS NULL", slabID, siaAppAccountID).
				Count(&count)
			stillInUse = count > 0
			return result
		})
		if err != nil {
			s.Logger().Error("failed to check slab usage",
				zap.String("slabID", slabID),
				zap.Error(err))
			continue
		}
		if stillInUse {
			continue
		}

		// 3c. No other app account tracks this slab, so the portal's slab pin
		// is now an orphan. indexd already unpinned it, so there's no real
		// data left to protect. Release pins, uploads, and quota.
		storageHash, hashErr := internal.NewSiaHash(slabID)
		if hashErr != nil {
			s.Logger().Error("invalid slab ID hash",
				zap.String("slabID", slabID),
				zap.Error(hashErr))
			continue
		}

		// 3d. Delete all pins for this hash (across all users)
		allPins, err := pinSvc.GetAllPinsByHash(ctx, storageHash)
		if err != nil {
			s.Logger().Error("failed to get pins by hash",
				zap.String("slabID", slabID),
				zap.Error(err))
			continue
		}

		for _, pin := range allPins {
			if err := pinSvc.DeletePin(ctx, pin.ID); err != nil {
				s.Logger().Error("failed to delete pin",
					zap.Uint("pinID", pin.ID),
					zap.Error(err))
			}
			// Emit unpinned event for quota adjustment
			quota.EmitStorageObjectUnpinned(ctx, s.Context(), pin, "")
		}

		// Delete the upload if it still exists
		if err := uploadSvc.DeleteUpload(ctx, storageHash); err != nil {
			if errors.Is(err, gorm.ErrRecordNotFound) {
				s.Logger().Debug("upload already deleted",
					zap.String("slabID", slabID))
			} else {
				s.Logger().Error("failed to delete upload",
					zap.String("slabID", slabID),
					zap.Error(err))
			}
		}
	}

	return nil
}

// GetAppsSummary aggregates app account data for a user's Sia account.
// ListApps returns a filtered, sorted, and paginated list of app accounts
// for the given user. It queries local SiaAppAccount records via GORM with
// queryutil filters/sorts/pagination, then enriches each result with app
// metadata from the indexd admin client.
func (s *SiaService) ListApps(ctx context.Context, userID uint, filters []queryutil.CrudFilter, sorts []queryutil.Sort, pagination queryutil.Pagination) ([]pluginCore.AppAccount, int64, error) {
	ctx, span := core.TraceMethod(ctx, "SiaService.ListApps")
	defer span.End()

	filters, err := dto.AppQueryPolicy().Normalize(filters, sorts)
	if err != nil {
		return nil, 0, err
	}
	if pagination == (queryutil.Pagination{}) {
		pagination = queryutil.DefaultPagination
	}
	if pagination.PageSize > 100 || pagination.End <= pagination.Start || pagination.End-pagination.Start != pagination.PageSize {
		return nil, 0, fmt.Errorf("invalid app pagination")
	}
	if _, err := queryutil.NewPagination(pagination.Start, pagination.PageSize); err != nil {
		return nil, 0, fmt.Errorf("invalid app pagination: %w", err)
	}

	// 1. Get the user's Sia account (provides siaAccountID for the filter)
	account, err := s.GetAccount(ctx, userID)
	if err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			// User has no Sia account yet — return empty list
			return []pluginCore.AppAccount{}, 0, nil
		}
		return nil, 0, fmt.Errorf("failed to get sia account: %w", err)
	}

	// 2. Build the GORM query with the injected sia_account_id filter
	//    plus any user-provided filters/sorts/pagination
	query := s.DB().Model(&siaDB.SiaAppAccount{}).
		Where("sia_account_id = ?", account.ID)

	// Apply user-provided filters
	query, err = builder.NewGORMBuilder(query, nil).Apply(query, filters)
	if err != nil {
		return nil, 0, fmt.Errorf("failed to apply app filters: %w", err)
	}

	// Apply sorts
	query = queryutil.ApplySort(query, sorts)

	// Get total count before pagination
	var total int64
	if err := query.Count(&total).Error; err != nil {
		return nil, 0, fmt.Errorf("failed to count app accounts: %w", err)
	}

	// Apply pagination
	query = queryutil.ApplyPagination(query, pagination)

	// 3. Execute query
	var appAccounts []siaDB.SiaAppAccount
	if err := query.Find(&appAccounts).Error; err != nil {
		return nil, 0, fmt.Errorf("failed to list app accounts: %w", err)
	}

	// 4. Enrich with indexd admin client data via a single bulk fetch
	adminClient := s.AdminClient()
	if adminClient == nil {
		return nil, 0, fmt.Errorf("admin client not configured")
	}

	// Fetch all accounts under the user's connect key in one round-trip
	accts, err := adminClient.Accounts(ctx, api.WithConnectKey(account.ConnectKey))
	if err != nil {
		return nil, 0, fmt.Errorf("failed to list indexd accounts: %w", err)
	}

	// Build a lookup map keyed by public key
	acctByPub := make(map[types.PublicKey]accounts.Account, len(accts))
	for _, acct := range accts {
		acctByPub[types.PublicKey(acct.AccountKey)] = acct
	}

	// 5. Enrich each local DB row with indexd data
	result := make([]pluginCore.AppAccount, 0, len(appAccounts))
	for _, appAcct := range appAccounts {
		pubKey := appAcct.AccountKey.PublicKey()

		acct, ok := acctByPub[pubKey]
		if !ok {
			// Keep the row visible so total stays consistent with the
			// returned page and users can still see/delete stale accounts.
			s.Logger().Warn("indexd account not found for app account",
				zap.Uint("appAccountID", appAcct.ID),
				zap.String("publicKey", hex.EncodeToString(pubKey[:])))
			result = append(result, pluginCore.AppAccount{PublicKey: pubKey})
			continue
		}

		result = append(result, pluginCore.AppAccount{
			PublicKey:   pubKey,
			Name:        acct.App.Name,
			Description: acct.App.Description,
			LogoURL:     acct.App.LogoURL,
			ServiceURL:  acct.App.ServiceURL,
			PinnedData:  acct.PinnedData,
			LastUsed:    acct.LastUsed,
		})
	}

	return result, total, nil
}

// PruneAccount prunes all pinned slabs across all app accounts for a user.
// It calls the admin client's PruneSlabs for each app account key, which
// removes slabs not currently referenced by any object.
func (s *SiaService) PruneAccount(ctx context.Context, userID uint) error {
	ctx, span := core.TraceMethod(ctx, "SiaService.PruneAccount")
	defer span.End()

	// 1. Get the user's Sia account
	account, err := s.GetAccount(ctx, userID)
	if err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return nil
		}
		return fmt.Errorf("failed to get sia account: %w", err)
	}
	appAccounts, err := s.ListAppAccounts(ctx, account.ID)
	if err != nil {
		return fmt.Errorf("failed to list app accounts: %w", err)
	}

	adminClient := s.AdminClient()
	if adminClient == nil {
		return fmt.Errorf("admin client not configured")
	}

	// 3. Prune each app account
	for _, appAcct := range appAccounts {
		pubKey := appAcct.AccountKey.PublicKey()
		if err := adminClient.PruneSlabs(ctx, pubKey); err != nil {
			s.Logger().Error("failed to prune account slabs",
				zap.Uint("appAccountID", appAcct.ID),
				zap.Error(err))
			continue
		}
	}

	return nil
}

// statsCacheTTL is how long cached StorageStats results are served before
// a fresh aggregate query runs. Stats don't need to be real-time — they're
// aggregate counts used for public/anonymized reporting.
const statsCacheTTL = 1 * time.Minute

type cachedStats struct {
	value     *core.ProtocolStorageStats
	expiresAt time.Time
}

var (
	statsCache atomic.Pointer[cachedStats]
	statsGroup xsync.Group
)

// StorageStats returns protocol-specific storage statistics for the Sia protocol.
// Results are cached for statsCacheTTL to avoid unbounded aggregate scans on
// every request. Concurrent callers after TTL expiry are coalesced via
// singleflight so only one goroutine runs the queries while the rest wait.
//
// The aggregate query runs COUNT(DISTINCT id), SUM(size), and
// SUM(json_extract(metadata, '$.redundancy.totalSize')) across uploads filtered
// by protocol + mime_type, plus a full count of sia_slabs.
//
// json_extract is valid on both supported databases: SQLite (JSON1 extension,
// built-in since 3.9) and MySQL 5.7+. The portal does not support PostgreSQL.
func (s *SiaService) StorageStats(ctx context.Context) (*core.ProtocolStorageStats, error) {
	ctx, span := core.TraceMethod(ctx, "SiaService.StorageStats")
	defer span.End()

	// Serve from cache if still valid. Return a copy to prevent callers
	// from mutating the cached value.
	if cached := statsCache.Load(); cached != nil && time.Now().Before(cached.expiresAt) {
		copied := *cached.value
		return &copied, nil
	}

	// Coalesce concurrent refreshes so only one goroutine runs the queries.
	v, err, _ := statsGroup.Do("storage_stats", func() (interface{}, error) {
		// Double-check after acquiring singleflight — another goroutine may
		// have already refreshed the cache.
		if cached := statsCache.Load(); cached != nil && time.Now().Before(cached.expiresAt) {
			return cached.value, nil
		}

		return s.queryStorageStats(ctx)
	})
	if err != nil {
		return nil, err
	}

	// Return a copy to prevent callers from mutating the cached value.
	result := v.(*core.ProtocolStorageStats)
	copied := *result
	return &copied, nil
}

// queryStorageStats runs the actual aggregate queries and caches the result.
func (s *SiaService) queryStorageStats(ctx context.Context) (*core.ProtocolStorageStats, error) {
	// Query slab upload counts, data sizes, and redundancy-scaled sizes
	// in a single SQL query using json_extract to pull TotalSize from
	// the metadata JSON column.
	//
	// Upload.Metadata stores: {"redundancy": {"minShards":N, "totalSectors":N, "dataSize":N, "totalSize":N}}
	// Upload.Size is DataSize (before redundancy); TotalSize includes redundancy.
	var slabStats struct {
		ObjectCount          uint64
		StorageBytes         uint64
		PhysicalStorageBytes uint64
	}
	err := db.RetryableComponentTransaction(s, ctx, func(tx *gorm.DB) *gorm.DB {
		return tx.Table("uploads").
			Select(`COUNT(DISTINCT id) as object_count,
				COALESCE(SUM(size), 0) as storage_bytes,
				COALESCE(SUM(json_extract(metadata, '$.redundancy.totalSize')), 0) as physical_storage_bytes`).
			Where("protocol = ? AND mime_type = ? AND deleted_at IS NULL",
				internal.ProtocolName, pluginCore.MimeTypeSiaSlab).
			Scan(&slabStats)
	})
	if err != nil {
		return nil, fmt.Errorf("failed to query slab upload stats: %w", err)
	}

	// Query distinct physical slab count from sia_slabs.
	var physicalUnitCount int64
	err = db.RetryableComponentTransaction(s, ctx, func(tx *gorm.DB) *gorm.DB {
		return tx.Model(&siaDB.SiaSlab{}).
			Where("deleted_at IS NULL").
			Count(&physicalUnitCount)
	})
	if err != nil {
		return nil, fmt.Errorf("failed to count physical slabs: %w", err)
	}

	result := &core.ProtocolStorageStats{
		ObjectCount:          slabStats.ObjectCount,
		StorageBytes:         slabStats.StorageBytes,
		PhysicalStorageBytes: slabStats.PhysicalStorageBytes,
		PhysicalUnitCount:    uint64(physicalUnitCount),
	}

	// Update cache.
	statsCache.Store(&cachedStats{
		value:     result,
		expiresAt: time.Now().Add(statsCacheTTL),
	})

	return result, nil
}
