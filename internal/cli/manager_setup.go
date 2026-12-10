package cli

import (
	"encoding/json"
	"errors"

	"github.com/digitalygo/smidja/internal/envai"
	"github.com/digitalygo/smidja/internal/manager"
	"github.com/digitalygo/smidja/internal/privateconfig"
)

type managerSetupConfig struct {
	EnvaiURL       string              `json:"envai_url"`
	EnvaiKeyEnv    string              `json:"envai_key_env"`
	Namespace      string              `json:"namespace"`
	Model          string              `json:"model"`
	SimulationTeam *privateconfig.Team `json:"simulation_lid,omitempty"`
	LocalFirstTeam *privateconfig.Team `json:"local_first_lid,omitempty"`
}

func runManagerSetup(args []string, d *Deps) error {
	var cfg managerSetupConfig
	if err := readServiceConfig(args, "manager-setup", d, &cfg); err != nil {
		return fail(d, err)
	}
	if cfg.SimulationTeam != nil && cfg.LocalFirstTeam != nil {
		return fail(d, errors.New("simulation_lid and local_first_lid are mutually exclusive"))
	}
	key, err := referencedSecret(d, cfg.EnvaiKeyEnv, "Envai API key", 1)
	if err != nil {
		return fail(d, err)
	}
	remote, err := envai.New(envai.Config{BaseURL: cfg.EnvaiURL, APIKey: key, HTTPClient: d.HTTPClient})
	if err != nil {
		return fail(d, err)
	}
	var result any
	var setupErr error
	if cfg.LocalFirstTeam != nil {
		var localFirst manager.LocalFirstBootstrapResult
		localFirst, setupErr = manager.BootstrapLocalFirst(d.Context, remote, cfg.Namespace, *cfg.LocalFirstTeam)
		result = localFirst
	} else if cfg.SimulationTeam != nil {
		var simulation manager.BootstrapSimulationResult
		simulation, setupErr = manager.BootstrapSimulation(d.Context, remote, cfg.Namespace, cfg.Model, *cfg.SimulationTeam, manager.SimulationTeamRevision)
		result = simulation
	} else {
		var simulation manager.BootstrapSimulationResult
		var bootstrap manager.BootstrapResult
		bootstrap, setupErr = manager.Bootstrap(d.Context, remote, cfg.Namespace, cfg.Model)
		simulation.BootstrapResult = bootstrap
		result = simulation
	}
	encoder := json.NewEncoder(d.Stdout)
	encoder.SetIndent("", "  ")
	if err = encoder.Encode(result); err != nil {
		return fail(d, err)
	}
	if setupErr != nil {
		return fail(d, setupErr)
	}
	return nil
}
