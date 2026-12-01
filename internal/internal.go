package internal

import (
	"time"
)

const (
	ProtocolName        = "sia"
	ProtocolDisplayName = "Sia"
)

const (
	FundingSyncCronSchedule        = "*/5 * * * *"
	AuthRequestCleanupCronSchedule = "*/5 * * * *"
	AuthRequestTTL                 = 10 * time.Minute
)

// AccountFundInterval is the funding interval used by indexd's account
// manager maintenance loop. indexd refunds every 5 minutes.
const AccountFundInterval = 5 * time.Minute

// AccountFundIntervalScaleFactor is the number of funding intervals per hour.
const AccountFundIntervalScaleFactor = time.Hour / AccountFundInterval // 12

// BandwidthBytesPerInterval is the bytes a user can transfer in one funding
// interval at the plan's sustained rate. This is the combined upload+download
// budget — actual redundancy overhead is accounted for at pin time via the
// quota plugin's CalculateScaledSize using slab metadata.
func BandwidthBytesPerInterval(bytesPerSec uint64) uint64 {
	return bytesPerSec * uint64(AccountFundInterval/time.Second)
}

// CalculateFundTargetBytes splits a user-wide interval target across the
// user's contracts. All of a user's app keys share one `user-<id>` quota and
// therefore one budget, so the target is independent of how many apps the user
// has connected. Actual redundancy overhead is accounted for at pin time.
func CalculateFundTargetBytes(numContracts, userTargetBytes uint64) uint64 {
	if numContracts == 0 {
		return 0
	}
	return userTargetBytes / numContracts
}

// PredictedBandwidthBytes computes the upload and download bytes a user could
// transfer in one funding interval at the plan's sustained rate. All of the
// user's apps share this budget, so the prediction does not scale with app
// count. Actual redundancy overhead is accounted for at pin time, not
// predicted ahead.
func PredictedBandwidthBytes(bytesPerSec uint64) (uploadBytes, downloadBytes uint64) {
	bytes := BandwidthBytesPerInterval(bytesPerSec)
	return bytes, bytes
}
