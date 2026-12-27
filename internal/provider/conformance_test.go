package provider

import (
	"testing"

	"github.com/openeverest/openeverest/provider-runtime/v2/conformance"
)

func TestUISchemaIsReconciled(t *testing.T) {
	conformance.UISchemaIsReconciled(t, conformance.Config{
		Provider: New(),
	})
}

func TestSupportedFieldsAreReconciled(t *testing.T) {
	conformance.SupportedFieldsAreReconciled(t, conformance.Config{
		Provider: New(),
	})
}
