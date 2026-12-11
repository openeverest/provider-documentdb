package provider

import (
	"encoding/json"
	"fmt"
	"reflect"

	cnpgv1 "github.com/cloudnative-pg/cloudnative-pg/api/v1"
	cnpgutils "github.com/cloudnative-pg/cloudnative-pg/pkg/utils"
	dbv1 "github.com/documentdb/documentdb-operator/api/v1"
	"github.com/robfig/cron"
	corev1 "k8s.io/api/core/v1"
	storagev1 "k8s.io/api/storage/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/resource"
	"k8s.io/apimachinery/pkg/util/validation"
	"k8s.io/apimachinery/pkg/util/validation/field"
	utilversion "k8s.io/apimachinery/pkg/util/version"
	"sigs.k8s.io/controller-runtime/pkg/client"

	corev1alpha1 "github.com/openeverest/openeverest/v2/api/core/v1alpha1"
	"github.com/openeverest/openeverest/v2/provider-runtime/controller"

	"github.com/openeverest/provider-documentdb/definition"
	"github.com/openeverest/provider-documentdb/internal/common"
)

// maxInstanceNameLength keeps the gateway Service name, the instance name
// behind gatewayServicePrefix, within the 63 characters of a DNS label.
const maxInstanceNameLength = validation.DNS1035LabelMaxLength - len(gatewayServicePrefix)

// Validate checks the rules about the Instance alone that the Provider CR
// cannot declare. The runtime has already checked the topology, components,
// versions, parameter schemas and supportedFields.
func (p *Provider) Validate(in controller.ValidationInput) controller.ValidationResult {
	var errs field.ErrorList
	spec := field.NewPath("spec")

	errs = append(errs, validateName(in.Instance.Name)...)
	errs = append(errs, validateEngine(in.Instance)...)

	// OpenEverest backups write to a BackupStorage, an object store. The
	// operator only takes VolumeSnapshots, which parameters.backup configures.
	if backup := in.Instance.Spec.Backup; backup != nil && (backup.Enabled || len(backup.Storages) > 0) {
		errs = append(errs, field.Forbidden(spec.Child("backup"), fmt.Sprintf(
			"provider %q does not back up to backup storages; schedule VolumeSnapshot backups with spec.parameters.backup",
			common.ProviderName)))
	}
	if in.Instance.Spec.DataSource != nil {
		errs = append(errs, field.Forbidden(spec.Child("dataSource"), fmt.Sprintf(
			"provider %q restores from the operator's backups; set spec.parameters.bootstrap.backup.name",
			common.ProviderName)))
	}

	params, err := parametersOf(in.Instance)
	if err != nil {
		// The runtime reports parameters that do not match the schema.
		return controller.ValidationResult{Errors: errs}
	}
	if params.Backup != nil && params.Backup.Schedule != "" {
		if _, err := cron.ParseStandard(params.Backup.Schedule); err != nil {
			errs = append(errs, field.Invalid(spec.Child("parameters", "backup", "schedule"),
				params.Backup.Schedule, "must be a cron expression of five fields, such as \"0 2 * * *\": "+err.Error()))
		}
	}

	errs = append(errs, validateTLS(params.TLS)...)

	if in.Old != nil {
		errs = append(errs, validateUpdate(in.Instance, in.Old, &in.Provider.Spec, params)...)
	}
	return controller.ValidationResult{Errors: errs}
}

// parametersOf decodes the instance-wide parameters, empty when unset.
func parametersOf(in *corev1alpha1.Instance) (definition.Parameters, error) {
	var params definition.Parameters
	if in.Spec.Parameters == nil || len(in.Spec.Parameters.Raw) == 0 {
		return params, nil
	}
	err := json.Unmarshal(in.Spec.Parameters.Raw, &params)
	return params, err
}

func validateName(name string) field.ErrorList {
	path := field.NewPath("metadata", "name")
	var errs field.ErrorList
	for _, msg := range validation.IsDNS1035Label(name) {
		errs = append(errs, field.Invalid(path, name, msg))
	}
	if len(name) > maxInstanceNameLength {
		errs = append(errs, field.TooLong(path, name, maxInstanceNameLength))
	}
	return errs
}

// validateEngine checks the engine fields the operator restricts further
// than supportedFields can say.
func validateEngine(in *corev1alpha1.Instance) field.ErrorList {
	var errs field.ErrorList
	path := field.NewPath("spec", "components").Key(common.ComponentEngine)
	engine, ok := in.Spec.Components[common.ComponentEngine]
	if !ok {
		return nil
	}

	if engine.Storage != nil && engine.Storage.Size.Sign() <= 0 {
		errs = append(errs, field.Required(path.Child("storage", "size"), "the size of the data volume"))
	}
	if engine.Resources != nil {
		for name := range engine.Resources.Limits {
			if name != corev1.ResourceCPU && name != corev1.ResourceMemory {
				errs = append(errs, field.NotSupported(path.Child("resources", "limits"), name,
					[]corev1.ResourceName{corev1.ResourceCPU, corev1.ResourceMemory}))
			}
		}
	}
	return errs
}

// validateUpdate checks the transitions the operator refuses, so they are
// rejected when the Instance is written instead of failing every Sync.
func validateUpdate(
	in, old *corev1alpha1.Instance,
	spec *corev1alpha1.ProviderSpec,
	params definition.Parameters,
) field.ErrorList {
	var errs field.ErrorList
	specPath := field.NewPath("spec")

	errs = append(errs, validateVersionChange(spec, in, old)...)

	oldParams, err := parametersOf(old)
	if err == nil {
		if params.BackupName() != oldParams.BackupName() {
			errs = append(errs, field.Forbidden(specPath.Child("parameters", "bootstrap"),
				"can only be set when the instance is created"))
		}
		errs = append(errs, validateTLSUpdate(params.TLS, oldParams.TLS)...)
	}

	// Core lets an unset userSecretRef be set later, but the gateway creates
	// its user from the Secret the instance started with.
	if in.Spec.UserSecretRef != nil && old.Spec.UserSecretRef == nil {
		errs = append(errs, field.Forbidden(specPath.Child("userSecretRef"),
			"can only be set when the instance is created"))
	}

	engine, oldEngine := in.Spec.Components[common.ComponentEngine], old.Spec.Components[common.ComponentEngine]
	if engine.Storage == nil || oldEngine.Storage == nil {
		return errs
	}
	storage := specPath.Child("components").Key(common.ComponentEngine).Child("storage")
	if engine.Storage.Size.Cmp(oldEngine.Storage.Size) < 0 {
		errs = append(errs, field.Forbidden(storage.Child("size"), fmt.Sprintf(
			"storage can only grow; %s is less than %s", engine.Storage.Size.String(), oldEngine.Storage.Size.String())))
	}
	if !reflect.DeepEqual(engine.Storage.StorageClass, oldEngine.Storage.StorageClass) {
		errs = append(errs, field.Forbidden(storage.Child("storageClass"),
			"the storage class cannot be changed after the instance is created"))
	}
	return errs
}

func validateVersionChange(
	spec *corev1alpha1.ProviderSpec,
	in, old *corev1alpha1.Instance,
) field.ErrorList {
	from := resolveEngineVersion(spec, old)
	to := resolveEngineVersion(spec, in)
	if from == "" || to == "" {
		return nil
	}
	fromVersion, err := utilversion.ParseSemantic(from)
	if err != nil {
		return nil
	}
	toVersion, err := utilversion.ParseSemantic(to)
	if err != nil {
		return nil
	}
	if !toVersion.LessThan(fromVersion) {
		return nil
	}
	return field.ErrorList{field.Forbidden(field.NewPath("spec", "version"),
		fmt.Sprintf("DocumentDB cannot be downgraded from %s to %s; choose %s or later", from, to, from))}
}

// resolveEngineVersion mirrors runtime resolution because Validate receives the
// Instance before the selected version bundle has filled in component versions.
func resolveEngineVersion(spec *corev1alpha1.ProviderSpec, in *corev1alpha1.Instance) string {
	if engine, ok := in.Spec.Components[common.ComponentEngine]; ok && engine.Version != "" {
		return engine.Version
	}
	if name := controller.EffectiveVersionBundleName(spec, in); name != "" {
		if bundle, err := controller.ResolveVersionBundle(spec, name); err == nil {
			return bundle.Components[common.ComponentEngine]
		}
	}
	if version := controller.GetDefaultVersion(spec, "documentdb"); version != nil {
		return version.Version
	}
	return ""
}

// ValidateReferences checks the objects the Instance names once they exist:
// the keys of the credentials Secret, and that the backup a new instance is
// restored from has completed and its credentials are known.
func (p *Provider) ValidateReferences(c *controller.Context) (field.ErrorList, error) {
	var errs field.ErrorList
	spec := field.NewPath("spec")

	if ref := c.Instance().Spec.UserSecretRef; ref != nil && ref.Name != "" {
		secret := &corev1.Secret{}
		err := c.Get(secret, ref.Name)
		switch {
		case apierrors.IsNotFound(err):
		case err != nil:
			return nil, fmt.Errorf("get user secret %q: %w", ref.Name, err)
		default:
			for _, key := range []string{credentialsKeyUsername, credentialsKeyPassword} {
				if len(secret.Data[key]) == 0 {
					errs = append(errs, field.Invalid(spec.Child("userSecretRef", "name"), ref.Name,
						fmt.Sprintf("the secret must have a non-empty %q key", key)))
				}
			}
		}
	}

	live := &dbv1.DocumentDB{}
	if err := c.Get(live, c.Name()); err == nil {
		// The gateway created its user from the Secret the DocumentDB names
		// and the operator refuses another one. The bootstrap has been used
		// as well; its backup may expire afterwards.
		if live.Spec.DocumentDbCredentialSecret != credentialsSecretName(c) {
			errs = append(errs, field.Forbidden(spec.Child("userSecretRef"), fmt.Sprintf(
				"the credentials secret cannot be changed after the instance is created; it is %q",
				live.Spec.DocumentDbCredentialSecret)))
		}
		storageErrs, err := validateStorageExpansion(c, live)
		if err != nil {
			return nil, err
		}
		errs = append(errs, storageErrs...)
		return errs, nil
	} else if !apierrors.IsNotFound(err) {
		return nil, fmt.Errorf("get DocumentDB: %w", err)
	}

	name := decodeParameters(c).BackupName()
	if name == "" {
		return errs, nil
	}

	backup := &dbv1.Backup{}
	err := c.Get(backup, name)
	switch {
	case apierrors.IsNotFound(err):
		return append(errs, field.NotFound(spec.Child("parameters", "bootstrap", "backup", "name"), name)), nil
	case err != nil:
		return nil, fmt.Errorf("get Backup %q: %w", name, err)
	case backup.Status.Phase != cnpgv1.BackupPhaseCompleted:
		return append(errs, field.Invalid(spec.Child("parameters", "bootstrap", "backup", "name"), name,
			fmt.Sprintf("the backup is not completed (phase %q)", backup.Status.Phase))), nil
	}

	// The restored data only opens with the credentials of its source. The
	// provider copies them while the source instance exists.
	if ref := c.Instance().Spec.UserSecretRef; ref == nil || ref.Name == "" {
		if exists, err := c.Exists(&corev1.Secret{}, credentialsSecretName(c)); err != nil {
			return nil, fmt.Errorf("get credentials secret: %w", err)
		} else if !exists {
			source, err := sourceCredentials(c, name)
			if err != nil {
				return nil, err
			}
			if source == nil {
				errs = append(errs, field.Required(spec.Child("userSecretRef"), fmt.Sprintf(
					"the instance %q the backup was taken from is gone: name a Secret with its username and password",
					backup.Spec.Cluster.Name)))
			}
		}
	}
	return errs, nil
}

func validateStorageExpansion(c *controller.Context, live *dbv1.DocumentDB) (field.ErrorList, error) {
	engine := c.Instance().Spec.Components[common.ComponentEngine]
	if engine.Storage == nil || live.Spec.Resource.Storage.PvcSize == "" {
		return nil, nil
	}
	current, err := resource.ParseQuantity(live.Spec.Resource.Storage.PvcSize)
	if err != nil {
		return nil, fmt.Errorf("parse current DocumentDB storage size %q: %w", live.Spec.Resource.Storage.PvcSize, err)
	}
	if engine.Storage.Size.Cmp(current) <= 0 {
		return nil, nil
	}

	name, err := storageClassName(c, live)
	if err != nil {
		return nil, err
	}
	if name == "" {
		return nil, nil
	}
	class := &storagev1.StorageClass{}
	if err := c.Client().Get(c.Context(), client.ObjectKey{Name: name}, class); err != nil {
		if apierrors.IsNotFound(err) {
			path := field.NewPath("spec", "components").Key(common.ComponentEngine).
				Child("storage", "storageClass")
			return field.ErrorList{field.NotFound(path, name)}, nil
		}
		return nil, fmt.Errorf("get StorageClass %q: %w", name, err)
	}
	if class.AllowVolumeExpansion != nil && *class.AllowVolumeExpansion {
		return nil, nil
	}
	path := field.NewPath("spec", "components").Key(common.ComponentEngine).Child("storage", "size")
	return field.ErrorList{field.Forbidden(path, fmt.Sprintf(
		"StorageClass %q does not allow volume expansion; use an expandable StorageClass or keep size %s",
		name, current.String()))}, nil
}

func storageClassName(c *controller.Context, live *dbv1.DocumentDB) (string, error) {
	if engine := c.Instance().Spec.Components[common.ComponentEngine]; engine.Storage != nil &&
		engine.Storage.StorageClass != nil && *engine.Storage.StorageClass != "" {
		return *engine.Storage.StorageClass, nil
	}
	if live.Spec.Resource.Storage.StorageClass != "" {
		return live.Spec.Resource.Storage.StorageClass, nil
	}

	pvcs := &corev1.PersistentVolumeClaimList{}
	if err := c.List(pvcs,
		client.InNamespace(c.Namespace()),
		client.MatchingLabels{
			cnpgutils.ClusterLabelName: c.Name(),
			cnpgutils.PvcRoleLabelName: string(cnpgutils.PVCRolePgData),
		},
	); err != nil {
		return "", fmt.Errorf("list data PVCs for DocumentDB %q: %w", c.Name(), err)
	}
	for i := range pvcs.Items {
		if name := pvcs.Items[i].Spec.StorageClassName; name != nil && *name != "" {
			return *name, nil
		}
	}

	classes := &storagev1.StorageClassList{}
	if err := c.Client().List(c.Context(), classes); err != nil {
		return "", fmt.Errorf("list StorageClasses: %w", err)
	}
	var newest *storagev1.StorageClass
	for i := range classes.Items {
		class := &classes.Items[i]
		if !isDefaultStorageClass(class) {
			continue
		}
		if newest == nil || class.CreationTimestamp.After(newest.CreationTimestamp.Time) {
			newest = class
		}
	}
	if newest == nil {
		return "", nil
	}
	return newest.Name, nil
}

func isDefaultStorageClass(class *storagev1.StorageClass) bool {
	for _, key := range []string{
		"storageclass.kubernetes.io/is-default-class",
		"storageclass.beta.kubernetes.io/is-default-class",
	} {
		if class.Annotations[key] == "true" {
			return true
		}
	}
	return false
}
