package v1

import (
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// Shared condition type constants (mirroring LogFlowVerifier semantics where applicable) to ensure
// consistent signaling across SummaryRule, MetricsExporter, and Verifier style controllers.
// These complement the per-CRD owner conditions (e.g., SummaryRuleOwner, MetricsExporterOwner) and
// are optional; controllers set them when implementing richer gating / lifecycle semantics.
const (
	// ConditionCriteria reflects evaluation of Spec.Criteria / Spec.CriteriaExpression gating.
	// Status=True => execution permitted (criteria matched); False => execution skipped.
	ConditionCriteria = "Criteria"
	// ConditionCompleted indicates the controller has finished processing successfully (terminal success).
	ConditionCompleted = "Completed"
	// ConditionFailed indicates terminal failure (will not retry automatically without spec change or manual intervention).
	ConditionFailed = "Failed"
	// ConditionBackfill reflects the current phase of a user-requested historical backfill.
	// Status=True when completed, Unknown when running/pending, False when failed.
	ConditionBackfill = "Backfill"
	// ConditionNotificationDelivery reports how the notifications of an AlertRule's latest settled
	// evaluation were delivered by the alerter that evaluated it. Status=True when every endpoint
	// accepted them, False when an endpoint failed or throttled them, Unknown while a changed spec
	// has no delivery result yet. Query execution stays in status.status and status.message.
	ConditionNotificationDelivery = "NotificationDelivery"
)

// Standardized reasons for shared conditions (subset reused from verifier conditions file to avoid duplication).
// Controllers may introduce additional reasons; these are the common baseline.
const (
	ReasonCriteriaNotMatched      = "CriteriaNotMatched"
	ReasonCriteriaExpressionError = "CriteriaExpressionError"
	ReasonCriteriaMatched         = "CriteriaMatched"

	ReasonDeliveryHealthy   = "DeliveryHealthy"
	ReasonDeliveryThrottled = "DeliveryThrottled"
	ReasonDeliveryFailed    = "DeliveryFailed"
	ReasonDeliveryPending   = "DeliveryPending"
)

// ConditionedObject defines interface for objects that can have conditions
// +k8s:deepcopy-gen=false
type ConditionedObject interface {
	GetCondition() *metav1.Condition
	SetCondition(condition metav1.Condition)
}
