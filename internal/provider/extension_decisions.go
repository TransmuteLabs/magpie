package provider

import (
	"context"
	"slices"

	"github.com/yetone/magpie/internal/catalog"
	sdk "github.com/yetone/magpie/pkg/extension"
)

func (binding *extensionAccount) decisionModelContext(ctx context.Context, model string, audio bool) bool {
	if binding.manifest.Contract.Version.Minor < 7 || !binding.manifest.Contract.Has(sdk.ModelDiscovery) ||
		!binding.descriptor.SupportsOperation(sdk.OperationSystemOne) {
		return false
	}
	models, err := binding.modelsContext(ctx)
	return err == nil && slices.ContainsFunc(models, func(entry catalog.Model) bool {
		return entry.ID == model && entry.Decides && len(entry.APIs) == 0 &&
			(!audio || slices.Contains(entry.InputModalities, "audio"))
	})
}

// ExtensionDecisionTakesAudio checks the selected account's decision catalog.
func (p Provider) ExtensionDecisionTakesAudio(ctx context.Context, model string) bool {
	return p.IsExtension() && p.Account.extension.decisionModelContext(ctx, p.OwnModelID(model), true)
}

func (p Provider) extensionDecisionModels() []catalog.Model {
	models, _ := p.extensionDecisionModelsKnownContext(context.Background())
	return models
}

func (p Provider) extensionDecisionModelsKnownContext(ctx context.Context) ([]catalog.Model, bool) {
	models, known := p.Account.listedModelsKnown(ctx)
	return slices.DeleteFunc(slices.Clone(models), func(model catalog.Model) bool { return !model.Decides }), known
}

func (p Provider) ExtensionListsDecisionModel(model string) bool {
	return p.IsExtension() && slices.ContainsFunc(p.extensionDecisionModels(), func(entry catalog.Model) bool {
		return entry.ID == model
	})
}
