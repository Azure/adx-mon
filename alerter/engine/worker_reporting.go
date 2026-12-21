package engine

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/Azure/adx-mon/alerter/alert"
	"github.com/Azure/adx-mon/alerter/rules"
	alertrulev1 "github.com/Azure/adx-mon/api/v1"
	"github.com/Azure/adx-mon/metrics"
	"github.com/Azure/adx-mon/pkg/logger"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/utils/clock"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

const (
	queryErrorNotificationTimeout = 30 * time.Second

	evaluationOutcomeSuccess               = metrics.AlertRuleEvaluationOutcomeSuccess
	evaluationOutcomeSetupError            = metrics.AlertRuleEvaluationOutcomeSetupError
	evaluationOutcomeUserError             = metrics.AlertRuleEvaluationOutcomeUserError
	evaluationOutcomeServiceError          = metrics.AlertRuleEvaluationOutcomeServiceError
	evaluationOutcomeCancelled             = metrics.AlertRuleEvaluationOutcomeCancelled
	evaluationOutcomeNotificationThrottled = metrics.AlertRuleEvaluationOutcomeNotificationThrottled
)

func (e *worker) handleQueryResult(ctx context.Context, result queryAttemptResult) {
	if err := ctx.Err(); err != nil {
		result.err = err
		e.finishAbortedQuery(result)
		return
	}
	if result.retry == nil {
		return
	}
	evaluation := result.retry.evaluation
	evalCli, isEvalCli := e.alertCli.(EvaluationAlertCli)
	sealEval := func(forceThrottled bool, extra []alert.SuppressedAlert, extraTotal int, incomplete bool) {
		if isEvalCli && result.retry.evalID != 0 {
			evalCli.SealEvaluation(result.retry.evalID, forceThrottled, extra, extraTotal, incomplete)
			result.retry.evalID = 0
		}
	}
	defer func() {
		// Reporting uses the lifecycle context, not the expired query budget.
		// Shutdown during delivery must not be recorded as notification failure,
		// and an evaluation it cut off settles as aborted.
		if err := ctx.Err(); err != nil {
			result.err = err
			e.finishAbortedQuery(result)
			return
		}
		sealEval(false, nil, 0, true)
		if result.retry.evaluationCancel != nil {
			result.retry.evaluationCancel()
		}
		evaluation.finish()
	}()

	err := result.err
	if result.setupError {
		evaluation.outcome = evaluationOutcomeSetupError
		logger.Errorf("Failed to wrap query=%s/%s on %s/%s: %s", e.rule.Namespace, e.rule.Name, e.kustoClient.Endpoint(e.rule.Database), e.rule.Database, err)
		e.updateAlertRuleStatus(ctx, evaluation, "Error", fmt.Sprintf("Failed to wrap query: %v", err))
		return
	}
	if err == nil && !result.retry.notificationsThrottled {
		sealEval(false, nil, 0, false)
		metrics.QueryHealth.WithLabelValues(e.rule.Namespace, e.rule.Name).Set(1)
		metrics.QueriesRunTotal.WithLabelValues().Inc()
		logger.Infof("Completed %s/%s in %s", e.rule.Namespace, e.rule.Name, e.clock.Since(evaluation.executionTime))
		logger.Infof("Query for %s/%s completed with %d entries found", e.rule.Namespace, e.rule.Name, evaluation.rows)
		e.updateAlertRuleStatus(ctx, evaluation, "Success", "")
		return
	}

	if result.retry.notificationsThrottled || errors.Is(err, alert.ErrTooManyRequests) {
		// This failed because we sent too many notifications.
		evaluation.outcome = evaluationOutcomeNotificationThrottled
		if overflow, ok := errors.AsType[*ThrottledNotificationsError](err); ok {
			result.retry.throttledAlerts.merge(overflow)
		}
		incomplete := err != nil && !errors.Is(err, alert.ErrTooManyRequests)
		if incomplete {
			logger.Errorf("Failed to collect throttled notifications for %s/%s: %s", e.rule.Namespace, e.rule.Name, err)
		}
		if isEvalCli && result.retry.evalID != 0 {
			extra := make([]alert.SuppressedAlert, 0, len(result.retry.throttledAlerts.Notifications))
			for _, n := range result.retry.throttledAlerts.Notifications {
				extra = append(extra, alert.SuppressedAlert{
					Title:    n.Title,
					Severity: clampInt64ToInt(n.Severity),
				})
			}
			if ctx.Err() != nil {
				return
			}
			sealEval(true, extra, result.retry.throttledAlerts.Total, incomplete)
			e.updateAlertRuleStatus(ctx, evaluation, "Throttled", "Too many notifications sent")
			return
		}
		summary := throttledNotificationSummary(&result.retry.throttledAlerts)
		if incomplete {
			summary += "<br/>The query results could not be fully processed; this table may be incomplete."
		}
		linkedSummary, linkErr := KustoQueryLinks(summary, result.retry.queryContext.Query, e.kustoClient.Endpoint(e.rule.Database), e.rule.Database)
		if linkErr != nil {
			logger.Errorf("Failed to create query links for throttled notification for %s/%s: %s", e.rule.Namespace, e.rule.Name, linkErr)
		} else {
			summary = linkedSummary
		}
		if ctx.Err() != nil {
			return
		}
		err := e.alertCli.Create(ctx, e.alertAddr, alert.Alert{
			Destination:   e.rule.Destination,
			Title:         fmt.Sprintf("Alert %s/%s has too many notifications in %s", e.rule.Namespace, e.rule.Name, e.region),
			Summary:       summary,
			Severity:      3,
			Source:        fmt.Sprintf("notification-failure/%s/%s", e.rule.Namespace, e.rule.Name),
			CorrelationID: fmt.Sprintf("notification-failure/%s/%s", e.rule.Namespace, e.rule.Name),
		})
		if ctx.Err() != nil {
			return
		}
		if err != nil {
			logger.Errorf("Failed to send alert for throttled notification for %s/%s: %s", e.rule.Namespace, e.rule.Name, err)
		}
		e.updateAlertRuleStatus(ctx, evaluation, "Throttled", "Too many notifications sent")
		return
	}

	if err != nil {
		// This failed because the query failed.
		logger.Errorf("Failed to execute query=%s/%s on %s/%s: %s", e.rule.Namespace, e.rule.Name, e.kustoClient.Endpoint(e.rule.Database), e.rule.Database, err)
		if ctx.Err() != nil {
			return
		}

		retryExhausted := isRetriableError(err)
		if !retryExhausted && !isUserError(err) {
			evaluation.outcome = evaluationOutcomeServiceError
			metrics.QueryHealth.WithLabelValues(e.rule.Namespace, e.rule.Name).Set(0)
			e.updateAlertRuleStatus(ctx, evaluation, "Error", fmt.Sprintf("Query execution failed: %v", err))
			return
		}
		if retryExhausted {
			evaluation.outcome = evaluationOutcomeServiceError
		} else {
			evaluation.outcome = evaluationOutcomeUserError
		}

		// Store the original query error before it gets overwritten
		originalQueryErr := err

		notificationCtx, cancel := e.notificationContext(ctx)
		defer cancel()

		summary, err := KustoQueryLinks(fmt.Sprintf("This query is failing to execute:<br/><br/><pre>%s</pre><br/><br/>", originalQueryErr.Error()), result.retry.queryContext.Query, e.kustoClient.Endpoint(e.rule.Database), e.rule.Database)
		if ctx.Err() != nil {
			return
		}
		if err != nil {
			if retryExhausted {
				metrics.QueryHealth.WithLabelValues(e.rule.Namespace, e.rule.Name).Set(0)
			}
			logger.Errorf("Failed to send failure alert for %s/%s: %s", e.rule.Namespace, e.rule.Name, err)
			metrics.NotificationUnhealthy.WithLabelValues(e.rule.Namespace, e.rule.Name).Set(1)
			e.updateAlertRuleStatus(ctx, evaluation, "Error", fmt.Sprintf("Query failed and unable to create failure alert: %v", originalQueryErr))
			return
		}

		endpointBaseName, _ := strings.CutPrefix(e.kustoClient.Endpoint(e.rule.Database), "https://")
		failureAlert := alert.Alert{
			Destination:   e.rule.Destination,
			Title:         fmt.Sprintf("Alert %s/%s has query errors on %s", e.rule.Namespace, e.rule.Name, e.kustoClient.Endpoint(e.rule.Database)),
			Summary:       summary,
			Severity:      3,
			Source:        fmt.Sprintf("%s/%s", e.rule.Namespace, e.rule.Name),
			CorrelationID: fmt.Sprintf("alert-failure/%s/%s/%s", endpointBaseName, e.rule.Namespace, e.rule.Name),
		}
		if ctx.Err() != nil {
			return
		}
		if isEvalCli {
			// The failure notice is delivered inside this evaluation, so its outcome counts toward
			// the evaluation's delivery health; the deferred seal closes the evaluation.
			if result.retry.evalID == 0 {
				result.retry.evalID = evalCli.BeginEvaluation(e.buildEvalMeta(result.retry.queryContext))
			}
			err = evalCli.EnqueueNotice(notificationCtx, result.retry.evalID, failureAlert)
		} else {
			err = e.alertCli.Create(notificationCtx, e.alertAddr, failureAlert)
		}

		if ctx.Err() != nil {
			return
		}
		if retryExhausted {
			metrics.QueryHealth.WithLabelValues(e.rule.Namespace, e.rule.Name).Set(0)
		}
		if err != nil {
			logger.Errorf("Failed to send failure alert for %s/%s/%s: %s", endpointBaseName, e.rule.Namespace, e.rule.Name, err)
			// Only set the notification as failed if we are not able to send a failure alert directly.
			metrics.NotificationUnhealthy.WithLabelValues(e.rule.Namespace, e.rule.Name).Set(1)
			e.updateAlertRuleStatus(ctx, evaluation, "Error", fmt.Sprintf("Query failed and unable to send failure alert: %v", originalQueryErr))
			return
		} else if !isEvalCli {
			metrics.NotificationUnhealthy.WithLabelValues(e.rule.Namespace, e.rule.Name).Set(0)
		}
		if retryExhausted {
			e.updateAlertRuleStatus(ctx, evaluation, "Error", fmt.Sprintf("Query failed after retry: %v", originalQueryErr))
		} else {
			// Query failed due to user error, so return the query to healthy.
			metrics.QueryHealth.WithLabelValues(e.rule.Namespace, e.rule.Name).Set(1)
			e.updateAlertRuleStatus(ctx, evaluation, "Error", fmt.Sprintf("Query failed with user error: %v", originalQueryErr))
		}
		return
	}
}

func (e *worker) finishAbortedQuery(result queryAttemptResult) {
	retry := result.retry
	if retry == nil {
		return
	}
	if evalCli, ok := e.alertCli.(EvaluationAlertCli); ok && retry.evalID != 0 {
		evalCli.AbortEvaluation(retry.evalID)
		retry.evalID = 0
	}
	retry.evaluation.outcome = evaluationOutcomeServiceError
	if errors.Is(result.err, context.Canceled) {
		retry.evaluation.outcome = evaluationOutcomeCancelled
	}
	if retry.evaluationCancel != nil {
		retry.evaluationCancel()
	}
	retry.evaluation.finish()
}

func (e *worker) notificationContext(ctx context.Context) (context.Context, context.CancelFunc) {
	return context.WithTimeout(ctx, queryErrorNotificationTimeout)
}

// updateAlertRuleStatus updates the query execution fields of the AlertRule status and leaves its
// conditions to their own writers. It skips an AlertRule that was deleted and recreated but does not
// check the generation, so a query still in flight across a spec change records its run. It also skips
// the write when the stored LastQueryTime is later than this execution's. The API server keeps
// LastQueryTime to the whole second, so two executions within one second are not ordered by it.
func (e *worker) updateAlertRuleStatus(ctx context.Context, evaluation *alertRuleEvaluation, status, message string) {
	// Skip status update if we don't have a Kubernetes client
	if e.ctrlCli == nil || ctx.Err() != nil {
		return
	}

	// Create a context for the status update using the passed-in context as parent
	updateCtx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()

	executionTimeMeta := metav1.NewTime(evaluation.executionTime)
	var skipped string
	err := updateStatusWithConflictRetry(updateCtx, e.ctrlCli, e.ruleKey(), func(alertRule *alertrulev1.AlertRule) bool {
		switch {
		case string(alertRule.UID) != e.rule.UID:
			skipped = "the AlertRule was recreated"
			return false
		case alertRule.Status.LastQueryTime.After(evaluation.executionTime):
			skipped = "a newer execution already reported"
			return false
		}
		alertRule.Status.LastQueryTime = executionTimeMeta
		if evaluation.alertsGenerated > 0 {
			alertRule.Status.LastAlertTime = executionTimeMeta
		}
		alertRule.Status.LastEvaluationDurationMilliseconds = evaluation.elapsed().Milliseconds()
		alertRule.Status.LastRowsReturned = int64(evaluation.rows)
		alertRule.Status.LastAlertsGenerated = int64(evaluation.alertsGenerated)
		alertRule.Status.Status = status
		alertRule.Status.Message = message
		return true
	})
	if err != nil {
		logger.Errorf("Failed to update AlertRule %s/%s status: %v", e.rule.Namespace, e.rule.Name, err)
		return
	}
	if skipped != "" {
		logger.Infof("Skipping status update for %s/%s: %s", e.rule.Namespace, e.rule.Name, skipped)
		return
	}

	logger.Debugf("Updated AlertRule %s/%s status: LastQueryTime=%v, Status=%s",
		e.rule.Namespace, e.rule.Name, evaluation.executionTime, status)
}

// updateAlertRuleCriteriaCondition writes the ConditionCriteria condition based on cached match evaluation.
// A worker that evaluates the rule also resets a NotificationDelivery condition left False by an older
// generation to Unknown, so a fixed spec does not stay failed while it has nothing to deliver.
// Both are written only while the live AlertRule is the object and generation the worker was loaded
// from, since the cached match belongs to that generation. It is safe/no-op when ctrlCli is not configured.
func (e *worker) updateAlertRuleCriteriaCondition(ctx context.Context) {
	if e.ctrlCli == nil {
		return
	}

	updateCtx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()

	// Build condition based on evaluation result
	condStatus := metav1.ConditionFalse
	reason := alertrulev1.ReasonCriteriaNotMatched
	message := "criteria map did not match or expression evaluated to false"
	if e.matchErr != nil {
		reason = alertrulev1.ReasonCriteriaExpressionError
		message = fmt.Sprintf("criteria expression error: %v", e.matchErr)
	} else if e.matchAllowed {
		condStatus = metav1.ConditionTrue
		reason = alertrulev1.ReasonCriteriaMatched
		message = "criteria/expression matched"
	}

	now := metav1.NewTime(e.clock.Now())
	err := updateStatusWithConflictRetry(updateCtx, e.ctrlCli, e.ruleKey(), func(alertRule *alertrulev1.AlertRule) bool {
		if string(alertRule.UID) != e.rule.UID || alertRule.Generation != e.rule.Generation {
			return false
		}
		changed := meta.SetStatusCondition(&alertRule.Status.Conditions, metav1.Condition{
			Type:               alertrulev1.ConditionCriteria,
			Status:             condStatus,
			Reason:             reason,
			Message:            message,
			ObservedGeneration: alertRule.GetGeneration(),
			LastTransitionTime: now,
		})
		delivery := meta.FindStatusCondition(alertRule.Status.Conditions, alertrulev1.ConditionNotificationDelivery)
		if e.matchErr == nil && e.matchAllowed && delivery != nil &&
			delivery.Status == metav1.ConditionFalse && delivery.ObservedGeneration != alertRule.Generation {
			meta.SetStatusCondition(&alertRule.Status.Conditions, metav1.Condition{
				Type:               alertrulev1.ConditionNotificationDelivery,
				Status:             metav1.ConditionUnknown,
				Reason:             alertrulev1.ReasonDeliveryPending,
				Message:            "No notification has been delivered for this generation yet",
				ObservedGeneration: alertRule.Generation,
				LastTransitionTime: now,
			})
			changed = true
		}
		return changed
	})
	if err != nil {
		logger.Errorf("Failed to update AlertRule %s/%s criteria condition: %v", e.rule.Namespace, e.rule.Name, err)
	}
}

func (e *worker) ruleKey() types.NamespacedName {
	return types.NamespacedName{Namespace: e.rule.Namespace, Name: e.rule.Name}
}

const (
	// statusUpdateAttempts bounds how often a status writer re-reads an AlertRule that another
	// status writer updated first.
	statusUpdateAttempts = 3

	deliveryStatusWriteTimeout = 10 * time.Second

	// deliveryStatusCloseBudget is the one deadline Close gives every delivery condition still to be
	// written, so the 50s notification drain and this flush stay inside the 60s termination grace period.
	deliveryStatusCloseBudget = 5 * time.Second

	// maxDeliveryMessageBytes caps the NotificationDelivery condition message.
	maxDeliveryMessageBytes = 512
)

// updateStatusWithConflictRetry gets the AlertRule, applies mutate, and updates the status subresource
// when mutate reports a change. On a conflict it re-reads the rule and applies mutate again, so writers
// that own different status fields never overwrite each other.
func updateStatusWithConflictRetry(ctx context.Context, cli client.Client, key types.NamespacedName, mutate func(*alertrulev1.AlertRule) bool) error {
	var err error
	for range statusUpdateAttempts {
		alertRule := &alertrulev1.AlertRule{}
		if err = cli.Get(ctx, key, alertRule); err != nil {
			return err
		}
		if !mutate(alertRule) {
			return nil
		}
		if err = cli.Status().Update(ctx, alertRule); !apierrors.IsConflict(err) {
			return err
		}
	}
	return err
}

// deliveryCondition rolls one settled evaluation up across its endpoints: any terminal failure gives
// DeliveryFailed, else any HTTP 429 gives DeliveryThrottled, else DeliveryHealthy. An evaluation that
// handed no endpoint a notification reports nothing, and so does one that shutdown cut off before it
// failed or was throttled anywhere, so the previous condition stays. The message names endpoints by
// their opaque IDs, never by URL.
func deliveryCondition(summary alert.EvalDeliverySummary) (metav1.Condition, bool) {
	var attempted bool
	var failed, throttled []string
	for _, ep := range summary.Endpoints {
		attempted = attempted || ep.Attempted
		if ep.FailureReason != "" {
			failed = append(failed, fmt.Sprintf("%s (%s)", ep.EndpointID, ep.FailureReason))
		} else if ep.Throttled {
			throttled = append(throttled, ep.EndpointID)
		}
	}

	cond := metav1.Condition{Type: alertrulev1.ConditionNotificationDelivery, Status: metav1.ConditionFalse}
	switch {
	case len(failed) > 0:
		cond.Reason = alertrulev1.ReasonDeliveryFailed
		cond.Message = "Delivery failed on " + strings.Join(failed, ", ")
		if len(throttled) > 0 {
			cond.Message += "; HTTP 429 from " + strings.Join(throttled, ", ")
		}
	case len(throttled) > 0:
		cond.Reason = alertrulev1.ReasonDeliveryThrottled
		cond.Message = "HTTP 429 from " + strings.Join(throttled, ", ")
	case !attempted || summary.Aborted:
		return metav1.Condition{}, false
	default:
		cond.Status = metav1.ConditionTrue
		cond.Reason = alertrulev1.ReasonDeliveryHealthy
		cond.Message = "Every endpoint accepted the notifications"
	}
	if len(cond.Message) > maxDeliveryMessageBytes {
		cond.Message = strings.ToValidUTF8(cond.Message[:maxDeliveryMessageBytes-3], "") + "..."
	}
	return cond, true
}

type deliveryStatusUpdate struct {
	key        types.NamespacedName
	uid        string
	generation int64
	evalID     uint64
	condition  metav1.Condition
}

// deliveryStatusWriter publishes NotificationDelivery conditions from a single goroutine. It keeps
// only the newest settled evaluation per AlertRule and drops an evaluation older than one it already
// accepted, so within one alerter process a late result never overwrites a newer one. A write that
// fails is logged and not tried again.
type deliveryStatusWriter struct {
	ctrlCli client.Client
	clock   clock.PassiveClock
	// stop ends every write once Close has spent closeBudget.
	stop        context.Context
	cancelStop  context.CancelFunc
	closeBudget time.Duration
	// unwritten counts the results Close had no budget left to write. Only run changes it, and Close
	// reads it after run has returned.
	unwritten int

	mu      sync.Mutex
	closed  bool
	pending map[types.NamespacedName]deliveryStatusUpdate
	latest  map[types.NamespacedName]uint64
	notify  chan struct{}
	wg      sync.WaitGroup
}

func newDeliveryStatusWriter(ctrlCli client.Client, clk clock.PassiveClock) *deliveryStatusWriter {
	w := &deliveryStatusWriter{
		ctrlCli: ctrlCli,
		clock:   clk,
		pending: make(map[types.NamespacedName]deliveryStatusUpdate),
		latest:  make(map[types.NamespacedName]uint64),
		notify:  make(chan struct{}, 1),
	}
	w.stop, w.cancelStop = context.WithCancel(context.Background())
	w.closeBudget = deliveryStatusCloseBudget
	w.wg.Add(1)
	go w.run()
	return w
}

// submit queues the delivery condition of an evaluation of rule. It drops an evaluation with nothing
// to report, one older than an evaluation already accepted for the rule, and anything after Close.
func (w *deliveryStatusWriter) submit(rule *rules.Rule, summary alert.EvalDeliverySummary) {
	cond, ok := deliveryCondition(summary)
	if !ok {
		return
	}
	key := types.NamespacedName{Namespace: rule.Namespace, Name: rule.Name}

	w.mu.Lock()
	defer w.mu.Unlock()
	if w.closed || summary.EvalID <= w.latest[key] {
		return
	}
	w.latest[key] = summary.EvalID
	w.pending[key] = deliveryStatusUpdate{key: key, uid: rule.UID, generation: rule.Generation, evalID: summary.EvalID, condition: cond}
	select {
	case w.notify <- struct{}{}:
	default:
	}
}

// Close stops accepting updates and gives everything still to be written, the write in flight
// included, one shared budget. It logs how many results it had no budget left to write.
func (w *deliveryStatusWriter) Close() {
	w.mu.Lock()
	if w.closed {
		w.mu.Unlock()
		return
	}
	w.closed = true
	close(w.notify)
	w.mu.Unlock()
	budget := time.AfterFunc(w.closeBudget, w.cancelStop)
	w.wg.Wait()
	budget.Stop()
	w.cancelStop()
	if w.unwritten > 0 {
		logger.Warnf("Shutdown left %d notification delivery conditions unwritten to AlertRule status", w.unwritten)
	}
}

func (w *deliveryStatusWriter) run() {
	defer w.wg.Done()
	for range w.notify {
		w.mu.Lock()
		batch := w.pending
		w.pending = make(map[types.NamespacedName]deliveryStatusUpdate)
		w.mu.Unlock()
		for _, u := range batch {
			if w.stop.Err() != nil { // Close has spent its budget
				w.mu.Lock()
				if u.evalID == w.latest[u.key] { // a result a newer one replaced would not be written either
					w.unwritten++
				}
				w.mu.Unlock()
				continue
			}
			w.writeDeliveryCondition(u)
		}
	}
}

// writeDeliveryCondition sets only the NotificationDelivery condition. It skips u when a newer
// evaluation of its rule has been accepted or the live AlertRule is not the object and generation
// evaluated, and a conflict retry checks both again. A write that fails is logged and dropped.
func (w *deliveryStatusWriter) writeDeliveryCondition(u deliveryStatusUpdate) {
	ctx, cancel := context.WithTimeout(w.stop, deliveryStatusWriteTimeout)
	defer cancel()
	err := updateStatusWithConflictRetry(ctx, w.ctrlCli, u.key, func(alertRule *alertrulev1.AlertRule) bool {
		w.mu.Lock()
		superseded := u.evalID < w.latest[u.key]
		w.mu.Unlock()
		if superseded || string(alertRule.UID) != u.uid || alertRule.Generation != u.generation {
			return false
		}
		cond := u.condition
		cond.ObservedGeneration = alertRule.Generation
		cond.LastTransitionTime = metav1.NewTime(w.clock.Now())
		return meta.SetStatusCondition(&alertRule.Status.Conditions, cond)
	})
	if err != nil {
		logger.Warnf("Failed to write notification delivery condition %s of AlertRule %s/%s (generation %d), not retrying: %v",
			u.condition.Reason, u.key.Namespace, u.key.Name, u.generation, err)
	}
}
