package operator

import (
	context "context"
	"testing"
	"time"

	alerterpkg "github.com/Azure/adx-mon/alerter"
	"github.com/Azure/adx-mon/alerter/alert"
	adxmonv1 "github.com/Azure/adx-mon/api/v1"
	"github.com/stretchr/testify/require"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
)

func TestAlerterReconciler_IsReady(t *testing.T) {
	scheme := runtime.NewScheme()
	require.NoError(t, adxmonv1.AddToScheme(scheme))
	require.NoError(t, appsv1.AddToScheme(scheme))

	alerter := &adxmonv1.Alerter{
		APIVersion: "adx-mon.azure.com/v1",
		Kind:       "Alerter",
		ObjectMeta: metav1.ObjectMeta{
			Name:      "test-alerter",
			Namespace: "default",
		},
	}

	dep := &appsv1.Deployment{
		ObjectMeta: metav1.ObjectMeta{
			Name:            "alerter",
			Namespace:       "default",
			Generation:      2,
			OwnerReferences: []metav1.OwnerReference{*metav1.NewControllerRef(alerter, adxmonv1.GroupVersion.WithKind("Alerter"))},
		},
		Spec: appsv1.DeploymentSpec{
			Replicas: new(int32(2)),
		},
		Status: appsv1.DeploymentStatus{
			ObservedGeneration: 2,
			Replicas:           2,
			UpdatedReplicas:    2,
			ReadyReplicas:      2,
			AvailableReplicas:  2,
		},
	}

	client := fake.NewClientBuilder().
		WithScheme(scheme).
		WithStatusSubresource(&adxmonv1.Alerter{}, &appsv1.Deployment{}).
		Build()
	require.NoError(t, client.Create(context.Background(), alerter))
	require.NoError(t, client.Create(context.Background(), dep))
	r := &AlerterReconciler{Client: client, Scheme: scheme}

	// Ready case
	result, err := r.IsReady(context.Background(), alerter)
	require.NoError(t, err)
	require.True(t, result.IsZero())

	// Not ready during rollout when old pods are ReadyReplicas==2 but ObservedGeneration/UpdatedReplicas lag or old replicas remain
	for _, st := range []appsv1.DeploymentStatus{
		{ObservedGeneration: 1, Replicas: 2, UpdatedReplicas: 2, ReadyReplicas: 2, AvailableReplicas: 2},
		{ObservedGeneration: 2, Replicas: 3, UpdatedReplicas: 2, ReadyReplicas: 2, AvailableReplicas: 2},
		{ObservedGeneration: 2, Replicas: 2, UpdatedReplicas: 1, ReadyReplicas: 2, AvailableReplicas: 2},
		{ObservedGeneration: 2, Replicas: 2, UpdatedReplicas: 2, ReadyReplicas: 2, AvailableReplicas: 1},
	} {
		dep.Status = st
		require.NoError(t, client.Status().Update(context.Background(), dep))
		result, err = r.IsReady(context.Background(), alerter)
		require.NoError(t, err)
		require.False(t, result.IsZero(), "deployment must not be marked Ready for status %+v", st)
	}

	// Not ready case
	dep.Spec.Replicas = new(int32(3))
	require.NoError(t, client.Update(context.Background(), dep))

	result, err = r.IsReady(context.Background(), alerter)
	require.NoError(t, err)
	require.False(t, result.IsZero())
}

func TestAlerterReconciler_CreateAlerter(t *testing.T) {
	scheme := runtime.NewScheme()
	require.NoError(t, clientgoscheme.AddToScheme(scheme))
	require.NoError(t, adxmonv1.AddToScheme(scheme))

	cluster := &adxmonv1.ADXCluster{
		APIVersion: "adx-mon.azure.com/v1",
		Kind:       "ADXCluster",
		ObjectMeta: metav1.ObjectMeta{
			Name:      "test-cluster",
			Namespace: "default",
			Labels: map[string]string{
				"app": "test-cluster",
			},
		},
		Spec: adxmonv1.ADXClusterSpec{
			ClusterName: "test-cluster",
			Endpoint:    "https://bring-your-own-adx-cluster",
			Databases: []adxmonv1.ADXClusterDatabaseSpec{
				{DatabaseName: "Metrics", TelemetryType: adxmonv1.DatabaseTelemetryMetrics},
				{DatabaseName: "Logs", TelemetryType: adxmonv1.DatabaseTelemetryLogs},
			},
		},
		Status: adxmonv1.ADXClusterStatus{
			Conditions: []metav1.Condition{{
				Type:   adxmonv1.ADXClusterConditionOwner,
				Status: metav1.ConditionTrue,
			}},
		},
	}

	alerter := &adxmonv1.Alerter{
		APIVersion: "adx-mon.azure.com/v1",
		Kind:       "Alerter",
		ObjectMeta: metav1.ObjectMeta{
			Name:      "test-alerter",
			Namespace: "default",
		},
		Spec: adxmonv1.AlerterSpec{
			NotificationEndpoints: []string{
				"http://notifier-a:8080",
				"https://notifier-b.example.com/team,prod?sig=1",
				"http://notifier-a:8080/",
			},
			ADXClusterSelector: &metav1.LabelSelector{
				MatchLabels: map[string]string{
					"app": "test-cluster",
				},
			},
		},
	}

	client := fake.NewClientBuilder().
		WithScheme(scheme).
		WithStatusSubresource(&adxmonv1.Alerter{}).
		Build()

	reconciler := &AlerterReconciler{Client: client, Scheme: scheme, waitForReadyReason: "WaitForReady"}

	require.NoError(t, client.Create(context.Background(), cluster))
	require.NoError(t, client.Create(context.Background(), alerter))

	result, err := reconciler.CreateAlerter(context.Background(), alerter)
	require.NoError(t, err)
	require.NotNil(t, result)

	updated := &adxmonv1.Alerter{}
	require.NoError(t, client.Get(context.Background(), types.NamespacedName{
		Name:      "test-alerter",
		Namespace: "default",
	}, updated))
	require.NotNil(t, meta.FindStatusCondition(updated.Status.Conditions, adxmonv1.AlerterConditionOwner))
	require.Empty(t, updated.Spec.AppliedProvisionState)

	dep := &appsv1.Deployment{}
	require.NoError(t, client.Get(context.Background(), types.NamespacedName{
		Name:      "alerter",
		Namespace: "default",
	}, dep))
	require.NotNil(t, dep.Spec.Template.Spec.TerminationGracePeriodSeconds)
	wantGrace := alerterpkg.TerminationGracePeriodSeconds(alert.DefaultDrainTimeout)
	require.Equal(t, wantGrace, *dep.Spec.Template.Spec.TerminationGracePeriodSeconds)
	require.Less(t, alerterpkg.ShutdownBudget(alert.DefaultDrainTimeout), time.Duration(*dep.Spec.Template.Spec.TerminationGracePeriodSeconds)*time.Second)
	require.Equal(t, defaultAlerterImage, dep.Spec.Template.Spec.Containers[0].Image)
	require.Equal(t, []string{
		"--alerter-address=http://notifier-a:8080",
		"--alerter-address=https://notifier-b.example.com/team,prod?sig=1",
		"--port=8080",
		"--kusto-endpoint=Logs=https://bring-your-own-adx-cluster",
		"--kusto-endpoint=Metrics=https://bring-your-own-adx-cluster",
	}, dep.Spec.Template.Spec.Containers[0].Args)
}

func TestAlerterReconciler_ReconcileUpdatesDeploymentDirectly(t *testing.T) {
	scheme := runtime.NewScheme()
	require.NoError(t, clientgoscheme.AddToScheme(scheme))
	require.NoError(t, adxmonv1.AddToScheme(scheme))

	prodCluster := &adxmonv1.ADXCluster{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "prod-cluster",
			Namespace: "default",
			Labels:    map[string]string{"env": "prod"},
		},
		Spec: adxmonv1.ADXClusterSpec{
			Endpoint: "https://prod.kusto.windows.net",
			Databases: []adxmonv1.ADXClusterDatabaseSpec{
				{DatabaseName: "ProdDB", TelemetryType: adxmonv1.DatabaseTelemetryMetrics},
			},
		},
		Status: adxmonv1.ADXClusterStatus{
			Conditions: []metav1.Condition{{
				Type:   adxmonv1.ADXClusterConditionOwner,
				Status: metav1.ConditionTrue,
			}},
		},
	}

	stagingCluster := &adxmonv1.ADXCluster{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "staging-cluster",
			Namespace: "default",
			Labels:    map[string]string{"env": "staging"},
		},
		Spec: adxmonv1.ADXClusterSpec{
			Endpoint: "https://staging.kusto.windows.net",
			Databases: []adxmonv1.ADXClusterDatabaseSpec{
				{DatabaseName: "StageDB", TelemetryType: adxmonv1.DatabaseTelemetryLogs},
			},
		},
		Status: adxmonv1.ADXClusterStatus{
			Conditions: []metav1.Condition{{
				Type:   adxmonv1.ADXClusterConditionOwner,
				Status: metav1.ConditionTrue,
			}},
		},
	}

	alerter := &adxmonv1.Alerter{
		ObjectMeta: metav1.ObjectMeta{
			Name:       "custom-alerter-cr",
			Namespace:  "default",
			Generation: 1,
		},
		Spec: adxmonv1.AlerterSpec{
			Image:                "alerter:v1",
			NotificationEndpoint: "http://legacy-notifier:8080",
			ADXClusterSelector: &metav1.LabelSelector{
				MatchLabels: map[string]string{"env": "prod"},
			},
		},
	}

	cli := fake.NewClientBuilder().
		WithScheme(scheme).
		WithObjects(prodCluster, stagingCluster, alerter).
		WithStatusSubresource(&adxmonv1.Alerter{}, &adxmonv1.ADXCluster{}).
		Build()

	r := &AlerterReconciler{Client: cli, Scheme: scheme, waitForReadyReason: "WaitForReady"}
	req := ctrl.Request{NamespacedName: types.NamespacedName{Namespace: "default", Name: "custom-alerter-cr"}}

	// Initial reconcile creates Deployment/alerter with single --alerter-address
	res, err := r.Reconcile(context.Background(), req)
	require.NoError(t, err)
	require.False(t, res.IsZero())

	dep := &appsv1.Deployment{}
	require.NoError(t, cli.Get(context.Background(), types.NamespacedName{Namespace: "default", Name: "alerter"}, dep))
	require.Equal(t, "alerter:v1", dep.Spec.Template.Spec.Containers[0].Image)
	require.Equal(t, []string{
		"--alerter-address=http://legacy-notifier:8080",
		"--port=8080",
		"--kusto-endpoint=ProdDB=https://prod.kusto.windows.net",
	}, dep.Spec.Template.Spec.Containers[0].Args)

	// Mark Deployment ready and inject a custom flag to ensure unrelated args are preserved
	dep.Spec.Template.Spec.Containers[0].Args = []string{
		"--alerter-address=http://legacy-notifier:8080",
		"--port=8080",
		"--concurrency=20",
		"--kusto-endpoint=ProdDB=https://prod.kusto.windows.net",
	}
	dep.Status = appsv1.DeploymentStatus{
		ObservedGeneration: dep.Generation,
		Replicas:           *dep.Spec.Replicas,
		UpdatedReplicas:    *dep.Spec.Replicas,
		ReadyReplicas:      *dep.Spec.Replicas,
		AvailableReplicas:  *dep.Spec.Replicas,
	}
	require.NoError(t, cli.Update(context.Background(), dep))
	dep.Status = appsv1.DeploymentStatus{
		ObservedGeneration: dep.Generation,
		Replicas:           *dep.Spec.Replicas,
		UpdatedReplicas:    *dep.Spec.Replicas,
		ReadyReplicas:      *dep.Spec.Replicas,
		AvailableReplicas:  *dep.Spec.Replicas,
	}
	require.NoError(t, cli.Status().Update(context.Background(), dep))

	// Reconcile transitions condition to Ready with zero Deployment update and no AppliedProvisionState
	res, err = r.Reconcile(context.Background(), req)
	require.NoError(t, err)
	require.True(t, res.IsZero())

	require.NoError(t, cli.Get(context.Background(), req.NamespacedName, alerter))
	require.Empty(t, alerter.Spec.AppliedProvisionState)
	cond := meta.FindStatusCondition(alerter.Status.Conditions, adxmonv1.AlerterConditionOwner)
	require.NotNil(t, cond)
	require.Equal(t, metav1.ConditionTrue, cond.Status)
	require.Equal(t, "Ready", cond.Reason)

	// Simulate legacy Deployment created with terminationGracePeriodSeconds=30 before upgrade
	dep.Spec.Template.Spec.TerminationGracePeriodSeconds = new(int64(30))

	// Migrate CR from single NotificationEndpoint to NotificationEndpoints, bump image and selector
	// WITHOUT bumping Generation first (simulating direct Deployment drift / fake-client update)
	alerter.Spec.Image = "alerter:v2"
	alerter.Spec.NotificationEndpoint = ""
	alerter.Spec.NotificationEndpoints = []string{
		"http://notifier-1:8080",
		"http://notifier-2:8080",
	}
	alerter.Spec.ADXClusterSelector = &metav1.LabelSelector{
		MatchLabels: map[string]string{"env": "staging"},
	}
	require.NoError(t, cli.Update(context.Background(), dep))
	require.NoError(t, cli.Update(context.Background(), alerter))

	res, err = r.Reconcile(context.Background(), req)
	require.NoError(t, err)
	require.False(t, res.IsZero())

	require.NoError(t, cli.Get(context.Background(), types.NamespacedName{Namespace: "default", Name: "alerter"}, dep))
	require.NotNil(t, dep.Spec.Template.Spec.TerminationGracePeriodSeconds)
	require.Equal(t, alerterpkg.TerminationGracePeriodSeconds(alert.DefaultDrainTimeout), *dep.Spec.Template.Spec.TerminationGracePeriodSeconds)
	require.Equal(t, "alerter:v2", dep.Spec.Template.Spec.Containers[0].Image)
	require.Equal(t, []string{
		"--alerter-address=http://notifier-1:8080",
		"--alerter-address=http://notifier-2:8080",
		"--port=8080",
		"--concurrency=20",
		"--kusto-endpoint=StageDB=https://staging.kusto.windows.net",
	}, dep.Spec.Template.Spec.Containers[0].Args)

	// Also verify Generation-bump update path updates Deployment/alerter in-place without AppliedProvisionState
	require.NoError(t, cli.Get(context.Background(), req.NamespacedName, alerter))
	require.Empty(t, alerter.Spec.AppliedProvisionState)
	alerter.Generation = 2
	alerter.Spec.NotificationEndpoints = []string{"http://notifier-3:8080"}
	require.NoError(t, cli.Update(context.Background(), alerter))

	res, err = r.Reconcile(context.Background(), req)
	require.NoError(t, err)
	require.False(t, res.IsZero())

	require.NoError(t, cli.Get(context.Background(), types.NamespacedName{Namespace: "default", Name: "alerter"}, dep))
	require.Equal(t, []string{
		"--alerter-address=http://notifier-3:8080",
		"--port=8080",
		"--concurrency=20",
		"--kusto-endpoint=StageDB=https://staging.kusto.windows.net",
	}, dep.Spec.Template.Spec.Containers[0].Args)

	// Custom --drain-timeout / -drain-timeout on the Deployment is preserved and drives terminationGracePeriodSeconds.
	for _, drainArgs := range [][]string{
		{"--drain-timeout=90s"},
		{"-drain-timeout=90s"},
		{"--drain-timeout", "90s"},
		{"-drain-timeout", "90s"},
	} {
		dep.Spec.Template.Spec.TerminationGracePeriodSeconds = new(int64(30))
		dep.Spec.Template.Spec.Containers[0].Args = append(
			[]string{"--alerter-address=http://notifier-3:8080"},
			append(drainArgs, "--port=8080", "--concurrency=20", "--kusto-endpoint=StageDB=https://staging.kusto.windows.net")...,
		)
		require.NoError(t, cli.Update(context.Background(), dep))

		res, err = r.Reconcile(context.Background(), req)
		require.NoError(t, err)
		require.False(t, res.IsZero())

		require.NoError(t, cli.Get(context.Background(), types.NamespacedName{Namespace: "default", Name: "alerter"}, dep))
		require.Equal(t, alerterpkg.TerminationGracePeriodSeconds(90*time.Second), *dep.Spec.Template.Spec.TerminationGracePeriodSeconds)
		require.Less(t, alerterpkg.ShutdownBudget(90*time.Second), time.Duration(*dep.Spec.Template.Spec.TerminationGracePeriodSeconds)*time.Second)
		for _, part := range drainArgs {
			require.Contains(t, dep.Spec.Template.Spec.Containers[0].Args, part)
		}
	}

	require.NoError(t, cli.Get(context.Background(), req.NamespacedName, alerter))
	require.Empty(t, alerter.Spec.AppliedProvisionState)
}

func TestAlerterReconciler_RejectsForeignDeployment(t *testing.T) {
	scheme := runtime.NewScheme()
	require.NoError(t, clientgoscheme.AddToScheme(scheme))
	require.NoError(t, adxmonv1.AddToScheme(scheme))
	cluster := &adxmonv1.ADXCluster{
		ObjectMeta: metav1.ObjectMeta{Name: "prod-cluster", Namespace: "default", Labels: map[string]string{"env": "prod"}},
		Spec: adxmonv1.ADXClusterSpec{
			Endpoint:  "https://prod.kusto.windows.net",
			Databases: []adxmonv1.ADXClusterDatabaseSpec{{DatabaseName: "Metrics", TelemetryType: adxmonv1.DatabaseTelemetryMetrics}},
		},
		Status: adxmonv1.ADXClusterStatus{
			Conditions: []metav1.Condition{{Type: adxmonv1.ADXClusterConditionOwner, Status: metav1.ConditionTrue}},
		},
	}
	owner := &adxmonv1.Alerter{ObjectMeta: metav1.ObjectMeta{Name: "first", Namespace: "default", UID: "first-uid"}}
	other := &adxmonv1.Alerter{
		ObjectMeta: metav1.ObjectMeta{Name: "second", Namespace: "default", UID: "second-uid"},
		Spec: adxmonv1.AlerterSpec{
			Image:                "other",
			NotificationEndpoint: "https://other.example",
			ADXClusterSelector:   &metav1.LabelSelector{MatchLabels: map[string]string{"env": "prod"}},
		},
	}
	dep := &appsv1.Deployment{
		ObjectMeta: metav1.ObjectMeta{
			Name: "alerter", Namespace: "default",
			OwnerReferences: []metav1.OwnerReference{*metav1.NewControllerRef(owner, adxmonv1.GroupVersion.WithKind("Alerter"))},
		},
	}
	dep.Spec.Template.Spec.Containers = []corev1.Container{{Name: "alerter", Image: "original", Args: []string{"--alerter-address=https://original.example"}}}
	cli := fake.NewClientBuilder().WithScheme(scheme).WithObjects(cluster, other, dep).WithStatusSubresource(other).Build()
	r := &AlerterReconciler{Client: cli, Scheme: scheme}

	_, err := r.CreateAlerter(t.Context(), other)
	require.ErrorContains(t, err, "not controlled by Alerter")
	_, _, err = r.reconcileDeployment(t.Context(), other)
	require.ErrorContains(t, err, "not controlled by Alerter")
	var got appsv1.Deployment
	require.NoError(t, cli.Get(t.Context(), types.NamespacedName{Namespace: dep.Namespace, Name: dep.Name}, &got))
	require.Equal(t, dep.Spec, got.Spec)
}

func TestAlerterReconciler_InvalidEndpointIsNotCopiedIntoStatus(t *testing.T) {
	scheme := runtime.NewScheme()
	require.NoError(t, adxmonv1.AddToScheme(scheme))
	alerter := &adxmonv1.Alerter{
		ObjectMeta: metav1.ObjectMeta{Name: "invalid", Namespace: "default"},
		Spec:       adxmonv1.AlerterSpec{NotificationEndpoints: []string{"https://hook.example:SECRET_PORT/path?sig=SECRET"}},
	}
	cli := fake.NewClientBuilder().WithScheme(scheme).WithObjects(alerter).WithStatusSubresource(alerter).Build()
	r := &AlerterReconciler{Client: cli, Scheme: scheme}
	key := types.NamespacedName{Namespace: alerter.Namespace, Name: alerter.Name}
	_, err := r.Reconcile(t.Context(), ctrl.Request{NamespacedName: key})
	require.NoError(t, err)
	require.NoError(t, cli.Get(t.Context(), key, alerter))
	cond := meta.FindStatusCondition(alerter.Status.Conditions, adxmonv1.AlerterConditionOwner)
	require.NotNil(t, cond)
	require.Equal(t, "InvalidSpec", cond.Reason)
	require.Equal(t, "invalid notification endpoint URL", cond.Message)
}

func TestAlerterReconciler_RejectsConflictingNotificationEndpoints(t *testing.T) {
	scheme := runtime.NewScheme()
	require.NoError(t, clientgoscheme.AddToScheme(scheme))
	require.NoError(t, adxmonv1.AddToScheme(scheme))

	for _, tc := range []struct {
		name string
		spec adxmonv1.AlerterSpec
	}{
		{
			name: "both set",
			spec: adxmonv1.AlerterSpec{
				NotificationEndpoint:  "http://notifier-a:8080",
				NotificationEndpoints: []string{"http://notifier-b:8080"},
				ADXClusterSelector:    &metav1.LabelSelector{},
			},
		},
		{
			name: "neither set",
			spec: adxmonv1.AlerterSpec{
				ADXClusterSelector: &metav1.LabelSelector{},
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			alerter := &adxmonv1.Alerter{
				ObjectMeta: metav1.ObjectMeta{
					Name:       "invalid-alerter",
					Namespace:  "default",
					UID:        "invalid-uid",
					Generation: 1,
				},
				Spec: tc.spec,
			}
			workingArgs := []string{
				"--alerter-address=http://existing-notifier:8080",
				"--port=8080",
				"--kusto-endpoint=ProdDB=https://prod.kusto.windows.net",
			}
			dep := &appsv1.Deployment{
				ObjectMeta: metav1.ObjectMeta{
					Name:            "alerter",
					Namespace:       "default",
					OwnerReferences: []metav1.OwnerReference{*metav1.NewControllerRef(alerter, adxmonv1.GroupVersion.WithKind("Alerter"))},
				},
			}
			dep.Spec.Template.Spec.Containers = []corev1.Container{{Name: "alerter", Image: "alerter:v1", Args: workingArgs}}

			cli := fake.NewClientBuilder().
				WithScheme(scheme).
				WithObjects(alerter, dep).
				WithStatusSubresource(&adxmonv1.Alerter{}).
				Build()

			r := &AlerterReconciler{Client: cli, Scheme: scheme}
			res, err := r.Reconcile(context.Background(), ctrl.Request{
				NamespacedName: types.NamespacedName{Namespace: "default", Name: "invalid-alerter"},
			})
			require.NoError(t, err)
			require.True(t, res.IsZero())

			require.NoError(t, cli.Get(context.Background(), types.NamespacedName{Namespace: "default", Name: "invalid-alerter"}, alerter))
			cond := meta.FindStatusCondition(alerter.Status.Conditions, adxmonv1.AlerterConditionOwner)
			require.NotNil(t, cond)
			require.Equal(t, metav1.ConditionFalse, cond.Status)
			require.Equal(t, "InvalidSpec", cond.Reason)

			var got appsv1.Deployment
			require.NoError(t, cli.Get(context.Background(), types.NamespacedName{Namespace: "default", Name: "alerter"}, &got))
			require.Equal(t, workingArgs, got.Spec.Template.Spec.Containers[0].Args, "running Deployment receivers must not be modified on InvalidSpec")
		})
	}
}

func TestAlerterReconciler_SecurityControlsValidation(t *testing.T) {
	scheme := runtime.NewScheme()
	require.NoError(t, adxmonv1.AddToScheme(scheme))
	require.NoError(t, clientgoscheme.AddToScheme(scheme))

	alerter := &adxmonv1.Alerter{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "test-alerter",
			Namespace: "default",
		},
		Spec: adxmonv1.AlerterSpec{
			Image:                "test-image:v1",
			NotificationEndpoint: "http://notifier:8080",
		},
	}

	cluster := &adxmonv1.ADXCluster{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "test-cluster",
			Namespace: "default",
			Labels: map[string]string{
				"app": "adx-mon",
			},
		},
		Spec: adxmonv1.ADXClusterSpec{
			Endpoint: "https://test.kusto.windows.net",
			Databases: []adxmonv1.ADXClusterDatabaseSpec{
				{DatabaseName: "test-db", TelemetryType: adxmonv1.DatabaseTelemetryMetrics},
			},
		},
		Status: adxmonv1.ADXClusterStatus{
			Conditions: []metav1.Condition{
				{Type: adxmonv1.ADXClusterConditionOwner, Status: metav1.ConditionTrue},
			},
		},
	}

	client := fake.NewClientBuilder().
		WithScheme(scheme).
		WithStatusSubresource(&adxmonv1.Alerter{}).
		Build()

	reconciler := &AlerterReconciler{Client: client, Scheme: scheme, waitForReadyReason: "WaitForReady"}

	require.NoError(t, client.Create(context.Background(), cluster))
	require.NoError(t, client.Create(context.Background(), alerter))

	result, err := reconciler.CreateAlerter(context.Background(), alerter)
	require.NoError(t, err)
	require.NotNil(t, result)

	// Verify that a deployment was created
	dep := &appsv1.Deployment{}
	require.NoError(t, client.Get(context.Background(), types.NamespacedName{
		Name:      "alerter",
		Namespace: "default",
	}, dep))

	// Validate pod security context (c0055 - Linux hardening)
	require.NotNil(t, dep.Spec.Template.Spec.SecurityContext, "Pod security context should be set")
	require.NotNil(t, dep.Spec.Template.Spec.SecurityContext.RunAsNonRoot, "runAsNonRoot should be set")
	require.True(t, *dep.Spec.Template.Spec.SecurityContext.RunAsNonRoot, "runAsNonRoot should be true")
	require.NotNil(t, dep.Spec.Template.Spec.SecurityContext.RunAsUser, "runAsUser should be set")
	require.Equal(t, int64(1000), *dep.Spec.Template.Spec.SecurityContext.RunAsUser, "runAsUser should be 1000")
	require.NotNil(t, dep.Spec.Template.Spec.SecurityContext.RunAsGroup, "runAsGroup should be set")
	require.Equal(t, int64(3000), *dep.Spec.Template.Spec.SecurityContext.RunAsGroup, "runAsGroup should be 3000")
	require.NotNil(t, dep.Spec.Template.Spec.SecurityContext.FSGroup, "fsGroup should be set")
	require.Equal(t, int64(65534), *dep.Spec.Template.Spec.SecurityContext.FSGroup, "fsGroup should be 65534")

	// Validate container security context
	require.Len(t, dep.Spec.Template.Spec.Containers, 1, "Should have exactly one container")
	container := dep.Spec.Template.Spec.Containers[0]
	require.NotNil(t, container.SecurityContext, "Container security context should be set")

	// c0016 - Allow privilege escalation should be false
	require.NotNil(t, container.SecurityContext.AllowPrivilegeEscalation, "allowPrivilegeEscalation should be set")
	require.False(t, *container.SecurityContext.AllowPrivilegeEscalation, "allowPrivilegeEscalation should be false")

	// c0013 - Privileged containers should be false
	require.NotNil(t, container.SecurityContext.Privileged, "privileged should be set")
	require.False(t, *container.SecurityContext.Privileged, "privileged should be false")

	// c0017 - Immutable container filesystem
	require.NotNil(t, container.SecurityContext.ReadOnlyRootFilesystem, "readOnlyRootFilesystem should be set")
	require.True(t, *container.SecurityContext.ReadOnlyRootFilesystem, "readOnlyRootFilesystem should be true")

	// c0055 - Linux hardening (capabilities)
	require.NotNil(t, container.SecurityContext.Capabilities, "capabilities should be set")
	require.NotNil(t, container.SecurityContext.Capabilities.Drop, "capabilities.drop should be set")
	require.Contains(t, container.SecurityContext.Capabilities.Drop, corev1.Capability("ALL"), "ALL capabilities should be dropped")

	// c0034 - Service account token mounting
	require.NotNil(t, dep.Spec.Template.Spec.AutomountServiceAccountToken, "automountServiceAccountToken should be explicitly set")
	require.True(t, *dep.Spec.Template.Spec.AutomountServiceAccountToken, "automountServiceAccountToken should be true in deployment")

	// Verify that service account has automountServiceAccountToken set to false
	sa := &corev1.ServiceAccount{}
	require.NoError(t, client.Get(context.Background(), types.NamespacedName{
		Name:      "alerter",
		Namespace: "default",
	}, sa))
	require.NotNil(t, sa.AutomountServiceAccountToken, "ServiceAccount automountServiceAccountToken should be explicitly set")
	require.False(t, *sa.AutomountServiceAccountToken, "ServiceAccount automountServiceAccountToken should be false")
}

func TestDesiredAlerterArgs_StripsBothFlagFormsAndPreservesKustoWhenEmpty(t *testing.T) {
	current := []string{
		"--alerter-address", "https://removed-space.example",
		"-alerter-address=https://removed-eq.example",
		"--port=8080",
		"--kusto-endpoint", "OldDB=https://old.kusto.windows.net",
		"-kusto-endpoint=LegacyDB=https://legacy.kusto.windows.net",
		"--concurrency=20",
	}

	got := desiredAlerterArgs(
		current,
		[]string{"https://new.example"},
		[]string{"ProdDB=https://prod.kusto.windows.net"},
	)
	require.Equal(t, []string{
		"--alerter-address=https://new.example",
		"--port=8080",
		"--concurrency=20",
		"--kusto-endpoint=ProdDB=https://prod.kusto.windows.net",
	}, got)

	preservedKusto := desiredAlerterArgs(
		current,
		[]string{"https://new.example"},
		nil,
	)
	require.Equal(t, []string{
		"--alerter-address=https://new.example",
		"--port=8080",
		"--kusto-endpoint", "OldDB=https://old.kusto.windows.net",
		"-kusto-endpoint=LegacyDB=https://legacy.kusto.windows.net",
		"--concurrency=20",
	}, preservedKusto)
}

func TestAlerterReconciler_RejectsIncompleteOrAmbiguousKustoMappings(t *testing.T) {
	readyCond := []metav1.Condition{{Type: adxmonv1.ADXClusterConditionOwner, Status: metav1.ConditionTrue}}
	federatedRole := adxmonv1.ClusterRoleFederated

	cases := []struct {
		name     string
		clusters []*adxmonv1.ADXCluster
		wantErr  string
	}{
		{
			name: "empty spec.databases",
			clusters: []*adxmonv1.ADXCluster{{
				ObjectMeta: metav1.ObjectMeta{Name: "byo-cluster", Namespace: "default", Labels: map[string]string{"env": "prod"}},
				Spec:       adxmonv1.ADXClusterSpec{Endpoint: "https://byo.kusto.windows.net"},
				Status:     adxmonv1.ADXClusterStatus{Conditions: readyCond},
			}},
			wantErr: "has no databases in spec.databases",
		},
		{
			name: "federated hub role",
			clusters: []*adxmonv1.ADXCluster{{
				ObjectMeta: metav1.ObjectMeta{Name: "hub-cluster", Namespace: "default", Labels: map[string]string{"env": "prod"}},
				Spec: adxmonv1.ADXClusterSpec{
					Endpoint: "https://hub.kusto.windows.net",
					Role:     &federatedRole,
					Databases: []adxmonv1.ADXClusterDatabaseSpec{
						{DatabaseName: "Metrics", TelemetryType: adxmonv1.DatabaseTelemetryMetrics},
					},
				},
				Status: adxmonv1.ADXClusterStatus{Conditions: readyCond},
			}},
			wantErr: "discovered databases are not enumerated in spec.databases",
		},
		{
			name: "missing resolved endpoint on one of multiple selected clusters",
			clusters: []*adxmonv1.ADXCluster{
				{
					ObjectMeta: metav1.ObjectMeta{Name: "valid-cluster", Namespace: "default", Labels: map[string]string{"env": "prod"}},
					Spec: adxmonv1.ADXClusterSpec{
						Endpoint:  "https://valid.kusto.windows.net",
						Databases: []adxmonv1.ADXClusterDatabaseSpec{{DatabaseName: "Metrics", TelemetryType: adxmonv1.DatabaseTelemetryMetrics}},
					},
					Status: adxmonv1.ADXClusterStatus{Conditions: readyCond},
				},
				{
					ObjectMeta: metav1.ObjectMeta{Name: "unresolved-cluster", Namespace: "default", Labels: map[string]string{"env": "prod"}},
					Spec: adxmonv1.ADXClusterSpec{
						Databases: []adxmonv1.ADXClusterDatabaseSpec{{DatabaseName: "Logs", TelemetryType: adxmonv1.DatabaseTelemetryLogs}},
					},
					Status: adxmonv1.ADXClusterStatus{Conditions: readyCond},
				},
			},
			wantErr: "has no resolved endpoint",
		},
		{
			name: "duplicate database across different clusters",
			clusters: []*adxmonv1.ADXCluster{
				{
					ObjectMeta: metav1.ObjectMeta{Name: "cluster-a", Namespace: "default", Labels: map[string]string{"env": "prod"}},
					Spec: adxmonv1.ADXClusterSpec{
						Endpoint:  "https://a.kusto.windows.net",
						Databases: []adxmonv1.ADXClusterDatabaseSpec{{DatabaseName: "Metrics", TelemetryType: adxmonv1.DatabaseTelemetryMetrics}},
					},
					Status: adxmonv1.ADXClusterStatus{Conditions: readyCond},
				},
				{
					ObjectMeta: metav1.ObjectMeta{Name: "cluster-b", Namespace: "default", Labels: map[string]string{"env": "prod"}},
					Spec: adxmonv1.ADXClusterSpec{
						Endpoint:  "https://b.kusto.windows.net",
						Databases: []adxmonv1.ADXClusterDatabaseSpec{{DatabaseName: "Metrics", TelemetryType: adxmonv1.DatabaseTelemetryMetrics}},
					},
					Status: adxmonv1.ADXClusterStatus{Conditions: readyCond},
				},
			},
			wantErr: `duplicate database "Metrics" across selected ADXClusters`,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			scheme := runtime.NewScheme()
			require.NoError(t, clientgoscheme.AddToScheme(scheme))
			require.NoError(t, adxmonv1.AddToScheme(scheme))

			alerter := &adxmonv1.Alerter{
				ObjectMeta: metav1.ObjectMeta{Name: "prod-alerter", Namespace: "default", UID: "alerter-uid", Generation: 1},
				Spec: adxmonv1.AlerterSpec{
					Image:                 "alerter:v1",
					NotificationEndpoints: []string{"https://hook.example"},
					ADXClusterSelector:    &metav1.LabelSelector{MatchLabels: map[string]string{"env": "prod"}},
				},
				Status: adxmonv1.AlerterStatus{
					Conditions: []metav1.Condition{{
						Type:               adxmonv1.AlerterConditionOwner,
						Status:             metav1.ConditionTrue,
						Reason:             "Ready",
						ObservedGeneration: 1,
					}},
				},
			}
			workingArgs := []string{
				"--alerter-address=https://hook.example",
				"--port=8080",
				"--kusto-endpoint=ManualDB=https://manual.kusto.windows.net",
			}
			dep := &appsv1.Deployment{
				ObjectMeta: metav1.ObjectMeta{
					Name:            "alerter",
					Namespace:       "default",
					OwnerReferences: []metav1.OwnerReference{*metav1.NewControllerRef(alerter, adxmonv1.GroupVersion.WithKind("Alerter"))},
				},
			}
			dep.Spec.Template.Spec.Containers = []corev1.Container{{Name: "alerter", Image: "alerter:v1", Args: workingArgs}}

			builder := fake.NewClientBuilder().WithScheme(scheme).WithObjects(alerter, dep).WithStatusSubresource(alerter)
			for _, c := range tc.clusters {
				builder = builder.WithObjects(c)
			}
			cli := builder.Build()
			r := &AlerterReconciler{Client: cli, Scheme: scheme}

			_, err := r.Reconcile(t.Context(), ctrl.Request{NamespacedName: types.NamespacedName{Namespace: "default", Name: "prod-alerter"}})
			require.ErrorContains(t, err, tc.wantErr)

			var got appsv1.Deployment
			require.NoError(t, cli.Get(t.Context(), types.NamespacedName{Namespace: "default", Name: "alerter"}, &got))
			require.Equal(t, workingArgs, got.Spec.Template.Spec.Containers[0].Args, "working Deployment must not be overwritten")
		})
	}
}

func TestAlerterReconciler_ScopesClusterListToAlerterNamespace(t *testing.T) {
	scheme := runtime.NewScheme()
	require.NoError(t, clientgoscheme.AddToScheme(scheme))
	require.NoError(t, adxmonv1.AddToScheme(scheme))

	readyCond := []metav1.Condition{{Type: adxmonv1.ADXClusterConditionOwner, Status: metav1.ConditionTrue}}
	sameNsCluster := &adxmonv1.ADXCluster{
		ObjectMeta: metav1.ObjectMeta{Name: "prod-cluster", Namespace: "default", Labels: map[string]string{"env": "prod"}},
		Spec: adxmonv1.ADXClusterSpec{
			Endpoint:  "https://prod.kusto.windows.net",
			Databases: []adxmonv1.ADXClusterDatabaseSpec{{DatabaseName: "Metrics", TelemetryType: adxmonv1.DatabaseTelemetryMetrics}},
		},
		Status: adxmonv1.ADXClusterStatus{Conditions: readyCond},
	}
	otherNsCluster := &adxmonv1.ADXCluster{
		ObjectMeta: metav1.ObjectMeta{Name: "foreign-cluster", Namespace: "other-ns", Labels: map[string]string{"env": "prod"}},
		Spec: adxmonv1.ADXClusterSpec{
			Endpoint:  "https://foreign.kusto.windows.net",
			Databases: []adxmonv1.ADXClusterDatabaseSpec{{DatabaseName: "Metrics", TelemetryType: adxmonv1.DatabaseTelemetryMetrics}},
		},
		Status: adxmonv1.ADXClusterStatus{Conditions: readyCond},
	}
	alerter := &adxmonv1.Alerter{
		ObjectMeta: metav1.ObjectMeta{Name: "prod-alerter", Namespace: "default", UID: "alerter-uid", Generation: 1},
		Spec: adxmonv1.AlerterSpec{
			Image:                 "alerter:v1",
			NotificationEndpoints: []string{"https://hook.example"},
			ADXClusterSelector:    &metav1.LabelSelector{MatchLabels: map[string]string{"env": "prod"}},
		},
	}

	cli := fake.NewClientBuilder().WithScheme(scheme).WithObjects(sameNsCluster, otherNsCluster, alerter).WithStatusSubresource(alerter).Build()
	r := &AlerterReconciler{Client: cli, Scheme: scheme}

	ready, data, err := r.templateData(t.Context(), alerter)
	require.NoError(t, err)
	require.True(t, ready)
	require.Equal(t, []string{"Metrics=https://prod.kusto.windows.net"}, data.KustoEndpoints)
}

func TestAlerterReconciler_SelectsAlerterContainerByName(t *testing.T) {
	dep := &appsv1.Deployment{}
	dep.Spec.Template.Spec.Containers = []corev1.Container{
		{Name: "sidecar", Image: "sidecar:v1", Args: []string{"--sidecar-flag"}},
		{Name: "alerter", Image: "alerter:v1", Args: []string{"--alerter-address=https://old.example", "--port=8080"}},
	}
	alerter := &adxmonv1.Alerter{ObjectMeta: metav1.ObjectMeta{Name: "test-alerter", Namespace: "default"}}
	data := &alerterTemplateData{
		Image:            "alerter:v2",
		AlerterEndpoints: []string{"https://new.example"},
		KustoEndpoints:   []string{"Metrics=https://prod.kusto.windows.net"},
	}

	changed, err := applyDesiredDeploymentSpec(dep, alerter, data)
	require.NoError(t, err)
	require.True(t, changed)
	require.Equal(t, "sidecar:v1", dep.Spec.Template.Spec.Containers[0].Image)
	require.Equal(t, []string{"--sidecar-flag"}, dep.Spec.Template.Spec.Containers[0].Args)
	require.Equal(t, "alerter:v2", dep.Spec.Template.Spec.Containers[1].Image)
	require.Equal(t, []string{
		"--alerter-address=https://new.example",
		"--port=8080",
		"--kusto-endpoint=Metrics=https://prod.kusto.windows.net",
	}, dep.Spec.Template.Spec.Containers[1].Args)

	missing := &appsv1.Deployment{ObjectMeta: metav1.ObjectMeta{Name: "alerter", Namespace: "default"}}
	missing.Spec.Template.Spec.Containers = []corev1.Container{{Name: "renamed", Image: "alerter:v1"}}
	changed, err = applyDesiredDeploymentSpec(missing, alerter, data)
	require.ErrorContains(t, err, `has no "alerter" container`)
	require.False(t, changed)
}

func TestAlerterReconciler_EmptyClusterSelectionIsNotReady(t *testing.T) {
	scheme := runtime.NewScheme()
	require.NoError(t, clientgoscheme.AddToScheme(scheme))
	require.NoError(t, adxmonv1.AddToScheme(scheme))

	alerter := &adxmonv1.Alerter{
		ObjectMeta: metav1.ObjectMeta{Name: "prod-alerter", Namespace: "default", UID: "alerter-uid", Generation: 1},
		Spec: adxmonv1.AlerterSpec{
			Image:                 "alerter:v1",
			NotificationEndpoints: []string{"https://hook.example"},
			ADXClusterSelector:    &metav1.LabelSelector{MatchLabels: map[string]string{"env": "missing"}},
		},
		Status: adxmonv1.AlerterStatus{
			Conditions: []metav1.Condition{{
				Type:               adxmonv1.AlerterConditionOwner,
				Status:             metav1.ConditionTrue,
				Reason:             "WaitForReady",
				ObservedGeneration: 1,
			}},
		},
	}
	workingArgs := []string{
		"--alerter-address=https://hook.example",
		"--port=8080",
		"--kusto-endpoint=ProdDB=https://prod.kusto.windows.net",
	}
	dep := &appsv1.Deployment{
		ObjectMeta: metav1.ObjectMeta{
			Name:            "alerter",
			Namespace:       "default",
			Generation:      1,
			OwnerReferences: []metav1.OwnerReference{*metav1.NewControllerRef(alerter, adxmonv1.GroupVersion.WithKind("Alerter"))},
		},
		Spec: appsv1.DeploymentSpec{Replicas: new(int32(1))},
		Status: appsv1.DeploymentStatus{
			ObservedGeneration: 1,
			Replicas:           1,
			UpdatedReplicas:    1,
			ReadyReplicas:      1,
			AvailableReplicas:  1,
		},
	}
	dep.Spec.Template.Spec.Containers = []corev1.Container{{Name: "alerter", Image: "alerter:v1", Args: workingArgs}}

	cli := fake.NewClientBuilder().WithScheme(scheme).WithObjects(alerter, dep).WithStatusSubresource(alerter, dep).Build()
	r := &AlerterReconciler{Client: cli, Scheme: scheme}

	res, err := r.Reconcile(t.Context(), ctrl.Request{NamespacedName: types.NamespacedName{Namespace: "default", Name: "prod-alerter"}})
	require.NoError(t, err)
	require.False(t, res.IsZero())

	require.NoError(t, cli.Get(t.Context(), types.NamespacedName{Namespace: "default", Name: "prod-alerter"}, alerter))
	cond := meta.FindStatusCondition(alerter.Status.Conditions, adxmonv1.AlerterConditionOwner)
	require.NotNil(t, cond)
	require.Equal(t, metav1.ConditionUnknown, cond.Status)
	require.Equal(t, "NotReady", cond.Reason)
	firstTransition := cond.LastTransitionTime

	// Subsequent reconcile while still NotReady must stay idempotent without installing CRDs or flipping condition.
	res, err = r.Reconcile(t.Context(), ctrl.Request{NamespacedName: types.NamespacedName{Namespace: "default", Name: "prod-alerter"}})
	require.NoError(t, err)
	require.Equal(t, 5*time.Minute, res.RequeueAfter)
	require.NoError(t, cli.Get(t.Context(), types.NamespacedName{Namespace: "default", Name: "prod-alerter"}, alerter))
	cond = meta.FindStatusCondition(alerter.Status.Conditions, adxmonv1.AlerterConditionOwner)
	require.NotNil(t, cond)
	require.Equal(t, "NotReady", cond.Reason)
	require.Equal(t, firstTransition, cond.LastTransitionTime)

	var got appsv1.Deployment
	require.NoError(t, cli.Get(t.Context(), types.NamespacedName{Namespace: "default", Name: "alerter"}, &got))
	require.Equal(t, workingArgs, got.Spec.Template.Spec.Containers[0].Args)
}
