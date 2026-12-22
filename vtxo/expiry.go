package vtxo

import (
	"math"
	"strings"

	"github.com/btcsuite/btcd/btcutil/v2"
	tapsdk "github.com/lightninglabs/tap-sdk"
	"github.com/lightninglabs/wavelength/lib/arkscript"
)

// ExpiryStatus represents the result of an expiry check.
type ExpiryStatus int

const (
	// ExpiryStatusSafe indicates the VTXO has plenty of time remaining.
	ExpiryStatusSafe ExpiryStatus = iota

	// ExpiryStatusNeedsRefresh indicates the VTXO should request refresh.
	ExpiryStatusNeedsRefresh

	// ExpiryStatusCritical indicates the unilateral time budget is active.
	// Automatic handling assesses package viability before choosing between
	// unilateral exit and continued cooperative refresh.
	ExpiryStatusCritical

	// ExpiryStatusExpired indicates the batch has already expired.
	ExpiryStatusExpired

	// ExpiryStatusUnknown indicates the VTXO carries no usable batch
	// expiry, so no expiry conclusion can be drawn from it. Callers must
	// decline to act rather than assume either extreme: treating a
	// missing expiry as "expired" would surrender live funds, and
	// treating it as "safe" would silently skip the refresh a real
	// deadline needs. It is appended last so the numeric values of the
	// existing statuses are unchanged.
	ExpiryStatusUnknown
)

// String returns a human-readable representation of the expiry status.
func (s ExpiryStatus) String() string {
	switch s {
	case ExpiryStatusSafe:
		return "safe"

	case ExpiryStatusNeedsRefresh:
		return "needs_refresh"

	case ExpiryStatusCritical:
		return "critical"

	case ExpiryStatusExpired:
		return "expired"

	case ExpiryStatusUnknown:
		return "unknown"

	default:
		return "unknown"
	}
}

// HasUsableBatchExpiry reports whether the descriptor carries a positive batch
// expiry consistent with its creation metadata. This is a consistency check,
// not authentication: legacy persisted deadlines may predate chain validation.
//
// New receive paths reject inconsistent metadata before persistence. Retain
// this guard for existing rows so an inconsistent legacy deadline cannot
// trigger an exit or expire a live coin. A zero creation height is permitted
// for recovery compatibility.
func HasUsableBatchExpiry(vtxo *Descriptor) bool {
	if vtxo == nil || vtxo.BatchExpiry <= 0 {
		return false
	}

	return vtxo.CreatedHeight <= 0 || vtxo.CreatedHeight <= vtxo.BatchExpiry
}

// ExpiryConfig holds configurable thresholds for VTXO expiry monitoring. These
// thresholds determine when refresh requests are sent and when VTXOs are
// escalated to the chain resolver.
//
// The dynamic calculation accounts for tree depth (each level requires an
// additional on-chain transaction for unilateral exit) and CSV delays.
type ExpiryConfig struct {
	// MinRefreshAmount returns the latest minimum replacement output
	// amount. Automatic one-for-one refresh cannot combine small inputs, so
	// inputs below this floor stay available for manual recovery and later
	// epochs. Nil preserves the behavior of callers without operator terms.
	MinRefreshAmount func() btcutil.Amount

	// MinAssetRefreshAmount returns the latest minimum carrier amount for
	// asset-bearing replacement outputs. When nil, asset refreshes fall
	// back to MinRefreshAmount.
	MinAssetRefreshAmount func() btcutil.Amount

	// CanAutoRefreshAsset reports whether automatic refresh is enabled and
	// the operator currently admits assetRef. When nil, asset-bearing VTXOs
	// do not auto-refresh so callers without asset verification fail
	// closed.
	CanAutoRefreshAsset func(assetRef string) bool

	// RefreshThresholdBlocks is the base number of blocks before batch
	// expiry at which a refresh request should be sent. The actual
	// threshold is adjusted based on tree depth.
	RefreshThresholdBlocks int32

	// CriticalThresholdBlocks is the base number of blocks before batch
	// expiry at which automatic handling assesses whether the VTXO's
	// unilateral package is viable. Must be less than
	// RefreshThresholdBlocks.
	CriticalThresholdBlocks int32

	// MinRefreshBuffer is the desired buffer (blocks) between refresh and
	// critical thresholds. A later free window can restrict maintenance.
	MinRefreshBuffer int32

	// TreeDepthMultiplier is multiplied by tree depth to calculate the
	// additional blocks needed for safe unilateral exit. Each tree level
	// requires broadcasting and confirming an additional transaction.
	TreeDepthMultiplier int32

	// MaxPaymentCLTV is the largest total Lightning payment CLTV that
	// automatic maintenance reserves above the VTXO's unilateral-exit and
	// cooperative-retry budgets. Zero disables the payment reserve.
	MaxPaymentCLTV int32

	// FreeRefreshWindow returns the operator-advertised number of blocks
	// before batch expiry in which refresh fees are waived. A nil callback
	// leaves eligibility to the seal-time zero-fee check. A zero window
	// disables automatic refresh before expiry. Critical exits remain
	// independent of this fee policy.
	FreeRefreshWindow func() uint32
}

// DefaultExpiryConfig returns sensible defaults for expiry configuration.
// These values provide approximately 1 day of warning for refresh and 6 hours
// of buffer before critical escalation on mainnet block times.
func DefaultExpiryConfig() *ExpiryConfig {
	return &ExpiryConfig{
		// ~1 day before batch expiry.
		RefreshThresholdBlocks: 144,

		// ~6 hours before batch expiry.
		CriticalThresholdBlocks: 36,

		// At least ~12 hours buffer.
		MinRefreshBuffer: 72,

		// ~1 hour per tree level.
		TreeDepthMultiplier: 6,
	}
}

// CheckExpiry evaluates a VTXO's expiry status given the current block height.
// It considers both the batch expiry and the tree depth (which affects
// unilateral exit time).
//
// The calculation ensures that:
//  1. Critical threshold always allows enough time for unilateral exit
//     (tree depth * multiplier + CSV delay).
//  2. Refresh threshold is always at least MinRefreshBuffer blocks before
//     critical.
func (c *ExpiryConfig) CheckExpiry(
	vtxo *Descriptor, currentHeight int32,
) ExpiryStatus {

	// Refuse to draw any conclusion from an expiry we cannot trust. This
	// must come first: every branch below is derived from BatchExpiry, so
	// a corrupt value would otherwise be indistinguishable from a real
	// deadline that has already passed.
	if !HasUsableBatchExpiry(vtxo) {
		return ExpiryStatusUnknown
	}

	blocksRemaining := vtxo.BatchExpiry - currentHeight

	// If batch has already expired, status is expired.
	if blocksRemaining <= 0 {
		return ExpiryStatusExpired
	}

	// Critical threshold: must have enough time for unilateral exit.
	criticalThreshold := c.CalculateCriticalThreshold(vtxo)

	if blocksRemaining <= criticalThreshold {
		return ExpiryStatusCritical
	}

	// Refresh threshold: should refresh well before critical.
	refreshThreshold := c.CalculateRefreshThreshold(vtxo)

	if blocksRemaining <= refreshThreshold {
		return ExpiryStatusNeedsRefresh
	}

	return ExpiryStatusSafe
}

// BlocksUntilExpiry returns the number of blocks until batch expiry.
func BlocksUntilExpiry(vtxo *Descriptor, currentHeight int32) int32 {
	return vtxo.BatchExpiry - currentHeight
}

// DetermineRefreshUrgency maps blocks remaining to urgency level using dynamic
// thresholds based on the VTXO's tree depth and CSV delay. This ensures that
// VTXOs with deeper trees or larger CSV delays are correctly prioritized since
// they require more time for unilateral exit.
func (c *ExpiryConfig) DetermineRefreshUrgency(
	vtxo *Descriptor, blocksRemaining int32,
) RefreshUrgency {

	criticalThreshold := c.CalculateCriticalThreshold(vtxo)
	if blocksRemaining <= criticalThreshold {

		// This case should ideally not be hit if called after
		// CheckExpiry, but is kept for robustness.
		return RefreshUrgencyCritical
	}

	refreshThreshold := c.CalculateRefreshThreshold(vtxo)

	// Elevated if less than half the dynamic refresh threshold remaining.
	if blocksRemaining <= refreshThreshold/2 {
		return RefreshUrgencyElevated
	}

	return RefreshUrgencyNormal
}

// exitTxDepth returns the number of transactions that must confirm in
// sequence before a unilateral exit can even begin its final CSV wait.
//
// Two segments stack. First the deepest commitment-tree path, since a VTXO
// with several ancestry fragments must land them all and they confirm in
// parallel, so the worst branch sets the pace. Then one recovery transaction
// per OOR hop between that commitment and this VTXO: those are strictly
// sequential, because each checkpoint spends the previous one. unroll already
// budgets fees this way (one recovery tx per ChainDepth hop), so the time
// budget has to agree or an exit is admitted with no room to finish.
func exitTxDepth(vtxo *Descriptor) int32 {
	depth := int64(vtxo.MaxTreeDepth())

	// A negative ChainDepth is rejected as invalid elsewhere; treat it as
	// zero here rather than letting it shorten the budget.
	if vtxo.ChainDepth > 0 {
		depth += int64(vtxo.ChainDepth)
	}

	if depth > math.MaxInt32 {
		return math.MaxInt32
	}

	return int32(depth)
}

// CalculateCriticalThreshold returns the dynamic critical threshold for a VTXO
// based on the depth of its unilateral-exit transaction chain and its CSV
// delay.
func (c *ExpiryConfig) CalculateCriticalThreshold(vtxo *Descriptor) int32 {
	treeDepthBuffer := exitTxDepth(vtxo) * c.TreeDepthMultiplier
	csvBuffer := int32(vtxo.RelativeExpiry)
	safeExitBuffer := treeDepthBuffer + csvBuffer

	return max(c.CriticalThresholdBlocks, safeExitBuffer)
}

// CalculateRefreshThreshold returns the desired maintenance boundary. This
// also triggers a fresh operator-terms lookup. Admission separately waits for
// the free window; a late window cannot postpone the critical-exit threshold.
func (c *ExpiryConfig) CalculateRefreshThreshold(vtxo *Descriptor) int32 {
	criticalThreshold := c.CalculateCriticalThreshold(vtxo)
	safetyFloor := c.effectiveRefreshSafetyFloor(
		vtxo, criticalThreshold,
	)
	refreshThreshold := max(
		c.RefreshThresholdBlocks,
		safetyFloor,
	)

	if c.FreeRefreshWindow == nil {
		return refreshThreshold
	}

	windowBlocks := c.FreeRefreshWindow()
	if windowBlocks == 0 ||
		uint64(windowBlocks) >= uint64(refreshThreshold) {
		return refreshThreshold
	}

	// Keep checking operator terms at the desired boundary if the cached
	// waiver opens too late. A widened window can then enable maintenance
	// without waiting until the old window or critical threshold is
	// reached.
	if uint64(windowBlocks) < uint64(safetyFloor) {
		return refreshThreshold
	}

	return int32(windowBlocks)
}

// CanReserveMaxPaymentCLTV reports whether a round-direct VTXO's known batch
// lifetime can satisfy the configured payment reserve and leave one healthy
// retry buffer. A missing creation height leaves the lifetime unknown. An OOR
// descendant also retains the reserve because refreshing it can mint a
// round-direct replacement with a new full batch lifetime.
func (c *ExpiryConfig) CanReserveMaxPaymentCLTV(vtxo *Descriptor) bool {
	if c == nil || vtxo == nil {
		return true
	}

	criticalThreshold := c.CalculateCriticalThreshold(vtxo)

	return c.canReserveMaxPaymentCLTV(vtxo, criticalThreshold)
}

// canReserveMaxPaymentCLTV applies the batch-lifetime guard using an already
// calculated critical threshold.
func (c *ExpiryConfig) canReserveMaxPaymentCLTV(vtxo *Descriptor,
	criticalThreshold int32) bool {

	if c.MaxPaymentCLTV <= 0 ||
		vtxo.ChainDepth > 0 || vtxo.CreatedHeight <= 0 ||
		vtxo.BatchExpiry <= vtxo.CreatedHeight {
		return true
	}

	requestedFloor := c.refreshSafetyFloor(criticalThreshold)
	batchLifetime := int64(vtxo.BatchExpiry) - int64(vtxo.CreatedHeight)
	minimumUsefulLifetime := int64(requestedFloor) +
		int64(max(c.MinRefreshBuffer, 0))

	// A fresh round-direct VTXO must remain healthy for at least one retry
	// buffer. Merely fitting the threshold would replace it again within a
	// few blocks. OOR descendants skip this check above because refreshing
	// them can mint a round-direct VTXO with a new full batch lifetime.
	return minimumUsefulLifetime <= batchLifetime
}

// effectiveRefreshSafetyFloor returns the configured payment reserve when a
// fresh VTXO can sustain it, and the ordinary exit-and-retry floor otherwise.
func (c *ExpiryConfig) effectiveRefreshSafetyFloor(vtxo *Descriptor,
	criticalThreshold int32) int32 {

	if !c.canReserveMaxPaymentCLTV(vtxo, criticalThreshold) {
		return c.baseRefreshSafetyFloor(criticalThreshold)
	}

	return c.refreshSafetyFloor(criticalThreshold)
}

// refreshSafetyFloor returns the earliest safe automatic-refresh boundary for
// a VTXO with the given critical threshold. It saturates instead of wrapping
// when a caller supplies an extreme policy value, because overflow would move
// refresh later and silently discard the configured payment reserve.
func (c *ExpiryConfig) refreshSafetyFloor(criticalThreshold int32) int32 {
	maxPaymentCLTV := max(c.MaxPaymentCLTV, 0)
	floor := int64(criticalThreshold) + int64(c.MinRefreshBuffer) +
		int64(maxPaymentCLTV)
	if floor > math.MaxInt32 {
		return math.MaxInt32
	}

	return int32(floor)
}

// baseRefreshSafetyFloor returns the ordinary exit and cooperative-retry
// boundary without a payment reserve. It is used when the known batch lifetime
// cannot ever satisfy MaxPaymentCLTV, so refreshing cannot repair the policy
// mismatch and must not create a paid refresh loop.
func (c *ExpiryConfig) baseRefreshSafetyFloor(criticalThreshold int32) int32 {
	floor := int64(criticalThreshold) + int64(c.MinRefreshBuffer)
	if floor > math.MaxInt32 {
		return math.MaxInt32
	}

	return int32(floor)
}

// InFreeRefreshWindow reports whether vtxo has a usable batch expiry with
// strictly positive remaining lifetime at currentHeight inside window blocks.
func InFreeRefreshWindow(vtxo *Descriptor, currentHeight int32,
	window uint32) bool {

	if window == 0 || currentHeight <= 0 || !HasUsableBatchExpiry(vtxo) {
		return false
	}

	remaining := BlocksUntilExpiry(vtxo, currentHeight)

	return remaining > 0 && uint64(remaining) <= uint64(window)
}

// ShouldWaitForFreeRefreshWindow reports whether automatic maintenance must
// wait for the advertised waiver. This also gates cohort admission and the
// unfunded-critical fallback. Expired reclaim may still request a free quote;
// manual operations and funded critical exits do not use this gate. Callers
// without operator terms rely on the round's mandatory zero-fee check.
func (c *ExpiryConfig) ShouldWaitForFreeRefreshWindow(vtxo *Descriptor,
	currentHeight int32) bool {

	if c == nil || c.FreeRefreshWindow == nil ||
		!HasUsableBatchExpiry(vtxo) {
		return false
	}

	window := c.FreeRefreshWindow()
	remaining := BlocksUntilExpiry(vtxo, currentHeight)

	return remaining > 0 && uint64(remaining) > uint64(window)
}

// hasAutoRefreshableAssetFields reports whether an asset-bearing descriptor
// carries valid metadata, keys, and a standard composed output script matching
// its BIP-322 join-auth spend path. Validating script binding before reserving
// prevents custom-policy or misbound asset VTXOs from churning PendingForfeit
// on every block epoch.
func hasAutoRefreshableAssetFields(desc *Descriptor) bool {
	if desc == nil ||
		desc.TaprootAssetRoot == nil ||
		desc.TaprootAssetRef == "" ||
		desc.TaprootAssetAmount == 0 ||
		desc.ClientKey.PubKey == nil ||
		desc.OperatorKey == nil {
		return false
	}

	if _, err := tapsdk.ParseAssetRef(
		strings.ToLower(
			strings.TrimSpace(desc.TaprootAssetRef),
		),
	); err != nil {
		return false
	}

	authSpend, err := arkscript.ComposedBoardingExitSpend(
		desc.ClientKey.PubKey, desc.OperatorKey, desc.RelativeExpiry,
		*desc.TaprootAssetRoot,
	)
	if err != nil {
		return false
	}

	return authSpend.VerifyBindsToPkScript(desc.PkScript) == nil
}

// canAutoRefreshAsset reports whether automatic refresh is permitted for desc's
// Taproot Asset under the configured daemon and operator admission policy.
func (c *ExpiryConfig) canAutoRefreshAsset(desc *Descriptor) bool {
	return c != nil &&
		c.CanAutoRefreshAsset != nil &&
		hasAutoRefreshableAssetFields(desc) &&
		c.CanAutoRefreshAsset(desc.TaprootAssetRef)
}

// minRefreshAmountFor returns the active minimum replacement output floor for
// desc. Asset-bearing VTXOs consult MinAssetRefreshAmount when configured so
// 330-sat carriers are evaluated independently of the plain Bitcoin floor.
func (c *ExpiryConfig) minRefreshAmountFor(desc *Descriptor) (btcutil.Amount,
	bool) {

	if c == nil {
		return 0, false
	}
	if desc != nil && desc.TaprootAssetRoot != nil &&
		c.MinAssetRefreshAmount != nil {
		return c.MinAssetRefreshAmount(), true
	}
	if c.MinRefreshAmount != nil {
		return c.MinRefreshAmount(), true
	}

	return 0, false
}

// canAutoRefresh checks window eligibility, asset admission, and the
// replacement output floor before automatic reservation.
// One-for-one maintenance preserves the input amount before fees, so a value
// below the current output floor cannot succeed even with a zero fee. Retain
// the original state and retry on later epochs; manual aggregation and funded
// critical exits do not use this gate.
func (c *ExpiryConfig) canAutoRefresh(desc *Descriptor, height int32) bool {
	if desc == nil {
		return false
	}
	if c.ShouldWaitForFreeRefreshWindow(desc, height) {
		return false
	}
	if desc.TaprootAssetRoot != nil && !c.canAutoRefreshAsset(desc) {
		return false
	}

	minAmount, hasFloor := c.minRefreshAmountFor(desc)

	return !hasFloor || desc.Amount >= minAmount
}
