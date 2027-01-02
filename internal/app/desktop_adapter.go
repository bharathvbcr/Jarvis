package app

import "errors"

// DesktopAdapter handles native desktop and browser profiles that attach to an
// existing process under a reviewed PolicyDocument.
type DesktopAdapter struct {
	AppName string
}

func (d *DesktopAdapter) Application() string { return d.AppName }

func (d *DesktopAdapter) NarrowBinding(_ *App, binding tenantBinding) (tenantBinding, error) {
	return binding, nil
}

func (d *DesktopAdapter) ValidateStartOptions(req StartRequest, binding tenantBinding) error {
	if req.Fault != "" && req.Fault != "none" {
		return errors.New("fault injection is only supported for jarvis-bank")
	}
	if req.Variant != "" && req.Variant != "none" {
		return errors.New("variant switch is only supported for jarvis-bank")
	}
	if isBrowserTarget(binding, req) {
		if req.BrowserMode != "" && req.BrowserMode != SessionModeHeadless && req.BrowserMode != SessionModeInteractive {
			return errors.New("unsupported browser session mode")
		}
		if req.BrowserDebugURL != "" {
			if err := ValidateLoopbackEndpoint(req.BrowserDebugURL); err != nil {
				return err
			}
		}
		return nil
	}
	if req.PID == 0 {
		return errPIDRequired(binding.Profile.Application)
	}
	return nil
}

func (d *DesktopAdapter) ValidateDiscoveryOptions(req DiscoveryRequest, binding tenantBinding) error {
	if req.PID == 0 {
		return errPIDRequired(binding.Profile.Application)
	}
	return nil
}

func (d *DesktopAdapter) LaunchArgs(StartRequest) []string { return nil }
