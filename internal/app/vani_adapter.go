package app

import (
	"errors"
	"fmt"

	"github.com/bharathvbcr/Manvi/manvi/workflow"
)

// VaniDesktopApplication is the application identifier of a Vani desktop
// session. It is separate from InputsApplication ("vani"), which stays a pure
// inputs catalog that the desktop loader refuses.
const VaniDesktopApplication = "vani-desktop"

// VaniBrowserApplication is the application identifier of a policy-gated Vani
// browser session bound to the reviewed "vani" inputs catalog.
const VaniBrowserApplication = "vani-browser"

// VaniDesktopAdapter is a DesktopAdapter whose parameters are held to a reviewed
// inputs catalog: a profile that names none gets the catalog's, and a profile
// that names one the catalog does not is refused.
type VaniDesktopAdapter struct {
	DesktopAdapter
	// CatalogApplication names the reviewed inputs catalog to bind.
	// Defaults to InputsApplication ("vani").
	CatalogApplication string
}

func (v *VaniDesktopAdapter) Application() string {
	if v.AppName != "" {
		return v.AppName
	}
	return VaniDesktopApplication
}

func (v *VaniDesktopAdapter) catalog() string {
	if v.CatalogApplication != "" {
		return v.CatalogApplication
	}
	return InputsApplication
}

func (v *VaniDesktopAdapter) NarrowBinding(a *App, binding tenantBinding) (tenantBinding, error) {
	catalog, err := a.inputsProfile(v.catalog())
	if err != nil {
		return tenantBinding{}, fmt.Errorf("vani desktop adapter failed to load reviewed parameter catalog: %w", err)
	}
	if len(binding.Profile.Parameters) == 0 {
		binding.Profile.Parameters = append([]workflow.Parameter(nil), catalog.Profile.Parameters...)
		return binding, nil
	}
	allowed := make(map[string]workflow.Parameter, len(catalog.Profile.Parameters))
	for _, param := range catalog.Profile.Parameters {
		allowed[param.Name] = param
	}
	for _, param := range binding.Profile.Parameters {
		if reviewed, ok := allowed[param.Name]; !ok || reviewed != param {
			return tenantBinding{}, errors.New("vani desktop profile widens the reviewed parameter catalog")
		}
	}
	return binding, nil
}
