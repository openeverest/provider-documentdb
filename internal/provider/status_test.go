package provider

import (
	"context"
	"testing"

	cnpgv1 "github.com/cloudnative-pg/cloudnative-pg/api/v1"
	dbv1 "github.com/documentdb/documentdb-operator/api/v1"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	corev1alpha1 "github.com/openeverest/openeverest/v2/api/core/v1alpha1"
	"github.com/openeverest/openeverest/v2/provider-runtime/controller"

	"github.com/openeverest/provider-documentdb/internal/common"
)

func statusContext(t *testing.T, db *dbv1.DocumentDB, objs ...client.Object) *controller.Context {
	t.Helper()
	scheme := runtime.NewScheme()
	require.NoError(t, corev1alpha1.AddToScheme(scheme))
	require.NoError(t, corev1.AddToScheme(scheme))
	require.NoError(t, cnpgv1.AddToScheme(scheme))
	require.NoError(t, dbv1.AddToScheme(scheme))

	in := &corev1alpha1.Instance{
		ObjectMeta: metav1.ObjectMeta{Name: db.Name, Namespace: db.Namespace},
		Spec: corev1alpha1.InstanceSpec{
			Components: map[string]corev1alpha1.ComponentSpec{
				common.ComponentEngine: {Replicas: ptr.To(int32(3))},
			},
		},
	}
	objects := append([]client.Object{in, db}, objs...)
	cl := fake.NewClientBuilder().WithScheme(scheme).WithObjects(objects...).Build()
	return controller.NewContext(context.Background(), cl, in, common.ProviderName)
}

func TestStatusReportsTerminalClusterProblems(t *testing.T) {
	t.Parallel()
	for _, tt := range []struct {
		phase  string
		reason string
	}{
		{phase: cnpgv1.PhaseUnrecoverable, reason: "Unrecoverable"},
		{phase: cnpgv1.PhaseUnknownPlugin, reason: "OperatorPluginMissing"},
		{phase: cnpgv1.PhaseFailurePlugin, reason: "OperatorPluginFailed"},
		{phase: cnpgv1.PhaseImageCatalogError, reason: "ImageCatalogInvalid"},
		{phase: cnpgv1.PhaseArchitectureBinaryMissing, reason: "UpgradeImageMissing"},
		{phase: cnpgv1.PhaseWaitingForUser, reason: "UserActionRequired"},
	} {
		t.Run(tt.phase, func(t *testing.T) {
			t.Parallel()
			db := &dbv1.DocumentDB{
				ObjectMeta: metav1.ObjectMeta{Name: "example", Namespace: "db"},
				Status:     dbv1.DocumentDBStatus{Status: tt.phase},
			}
			status, err := New().Status(statusContext(t, db))
			require.NoError(t, err)
			require.Len(t, status.Problems, 1)
			assert.Equal(t, tt.reason, status.Problems[0].Reason)
			assert.Equal(t, tt.phase, status.Problems[0].Message)
			assert.True(t, status.Problems[0].Terminal)
		})
	}
}

func TestStatusReportsTLSFailures(t *testing.T) {
	t.Parallel()
	cluster := &cnpgv1.Cluster{
		ObjectMeta: metav1.ObjectMeta{Name: "example", Namespace: "db"},
		Status:     cnpgv1.ClusterStatus{ReadyInstances: 3},
	}
	db := &dbv1.DocumentDB{
		ObjectMeta: metav1.ObjectMeta{Name: "example", Namespace: "db"},
		Status: dbv1.DocumentDBStatus{
			Status: phaseHealthy,
			TLS: &dbv1.TLSStatus{
				Message: "Provided secret missing tls.crt",
			},
		},
	}

	status, err := New().Status(statusContext(t, db, cluster))
	require.NoError(t, err)
	require.Len(t, status.Problems, 1)
	assert.Equal(t, "TLSCertificatesNotReady", status.Problems[0].Reason)
	assert.True(t, status.Problems[0].Terminal)
}

func TestStatusKeepsTLSIssuanceProgressing(t *testing.T) {
	t.Parallel()
	cluster := &cnpgv1.Cluster{
		ObjectMeta: metav1.ObjectMeta{Name: "example", Namespace: "db"},
		Status:     cnpgv1.ClusterStatus{ReadyInstances: 3},
	}
	db := &dbv1.DocumentDB{
		ObjectMeta: metav1.ObjectMeta{Name: "example", Namespace: "db"},
		Status: dbv1.DocumentDBStatus{
			Status: phaseHealthy,
			TLS: &dbv1.TLSStatus{
				Message: "Waiting for cert-manager certificate to become ready",
			},
		},
	}

	status, err := New().Status(statusContext(t, db, cluster))
	require.NoError(t, err)
	assert.Empty(t, status.Problems)
	assert.Equal(t, db.Status.TLS.Message, status.Message)
}
