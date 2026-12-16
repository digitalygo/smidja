package cli

import (
	"bytes"
	"encoding/json"
	"strings"
	"testing"

	"github.com/digitalygo/smidja/internal/privateconfig"
)

func TestManagerPlanSimulationListenPolicy(t *testing.T) {
	cfg := validManagerConfig(t)
	cfg.ChatGPTPlanSimulation = true
	cfg.Listen = "127.0.0.1:8787"
	if err := validateManagerListen(&cfg); err != nil {
		t.Fatal(err)
	}
	cfg.Listen = "localhost:8787"
	if err := validateManagerListen(&cfg); err != nil {
		t.Fatal(err)
	}
	for _, address := range []string{"0.0.0.0:8787", ":8787", "example.org:8787"} {
		cfg.Listen = address
		if validateManagerListen(&cfg) == nil {
			t.Fatalf("simulation non-loopback %s accepted", address)
		}
	}
	cfg.Listen = "0.0.0.0:8787"
	cfg.BehindTLSProxy = true
	if validateManagerListen(&cfg) == nil {
		t.Fatal("simulation behind proxy accepted")
	}
	cfg.Listen = "127.0.0.1:8787"
	if validateManagerListen(&cfg) == nil {
		t.Fatal("simulation loopback with proxy accepted")
	}
	cfg.ChatGPTPlanSimulation = false
	cfg.Listen = "0.0.0.0:8787"
	cfg.BehindTLSProxy = true
	if err := validateManagerListen(&cfg); err != nil {
		t.Fatal(err)
	}
}

func TestManagerPlanConfigWiring(t *testing.T) {
	d := serviceDeps()
	cfg := validManagerConfig(t)
	cfg.ChatGPTPlanSimulation = true
	cfg.SimulatorDeviceTokenEnv = "SIMULATOR"
	cfg.CEOPlanModel = "custom-plan"
	cfg.ManagedTeams = map[string]privateconfig.Team{
		"company": {Name: "Company", Agents: []privateconfig.Agent{{Name: "manager", Instructions: "Coordinate", Model: "vendor/root"}}},
	}
	server, store, err := buildManager(cfg, d)
	if err != nil {
		t.Fatal(err)
	}
	server.Close()
	store.Close()
	loaded := managerFileConfig{}
	path := configPath(t, cfg)
	if err := readServiceConfig([]string{"--config", path}, "manager", d, &loaded); err != nil {
		t.Fatal(err)
	}
	if !loaded.ChatGPTPlanSimulation || loaded.CEOPlanModel != "custom-plan" || loaded.SimulatorDeviceTokenEnv != "SIMULATOR" || len(loaded.ManagedTeams) != 1 {
		t.Fatalf("loaded = %+v", loaded)
	}
	data, _ := json.Marshal(cfg)
	var raw map[string]any
	if err := json.Unmarshal(data, &raw); err != nil || raw["chatgpt_plan_simulation"] != true || raw["ceo_plan_model"] != "custom-plan" || raw["simulator_device_token_env"] != "SIMULATOR" {
		t.Fatalf("json = %s %v", data, err)
	}
	if strings.Contains(string(data), "AAECAwQFBgcICQoLDA0ODxAREhMUFRYXGBkaGxwdHh8") {
		t.Fatal("simulator token value persisted in config JSON")
	}
	if _, ok := raw["managed_teams"]; !ok {
		t.Fatal("managed_teams missing in json")
	}
}

func TestManagerPlanConfigValidation(t *testing.T) {
	d := serviceDeps()
	for _, mutate := range []func(*managerFileConfig){
		func(c *managerFileConfig) { c.ChatGPTPlanSimulation = true; c.BehindTLSProxy = true },
		func(c *managerFileConfig) { c.ChatGPTPlanSimulation = true; c.CEOPlanModel = " bad" },
		func(c *managerFileConfig) {
			c.ManagedTeams = map[string]privateconfig.Team{"bad/id": {Name: "X", Agents: []privateconfig.Agent{{Name: "a", Instructions: "Work", Model: "vendor/model"}}}}
		},
		func(c *managerFileConfig) {
			c.ManagedTeams = map[string]privateconfig.Team{"ok": {Name: "X", Agents: []privateconfig.Agent{{Name: "a", Instructions: "Work", Model: "simulated-smidr", ModelSource: "unknown"}}}}
		},
	} {
		cfg := validManagerConfig(t)
		cfg.SimulatorDeviceTokenEnv = "SIMULATOR"
		mutate(&cfg)
		server, store, err := buildManager(cfg, d)
		if err == nil {
			server.Close()
			store.Close()
			t.Fatalf("bad plan config accepted %+v", cfg)
		}
	}
}

func TestManagerSimulatorDeviceTokenEnablement(t *testing.T) {
	const valid = "AAECAwQFBgcICQoLDA0ODxAREhMUFRYXGBkaGxwdHh8"
	depsWith := func(env map[string]string) *Deps {
		d := serviceDeps()
		base := d.Env
		d.Env = func(key string) string {
			if value, ok := env[key]; ok {
				return value
			}
			return base(key)
		}
		return d
	}
	t.Run("missing reference", func(t *testing.T) {
		cfg := validManagerConfig(t)
		cfg.ChatGPTPlanSimulation = true
		if server, store, err := buildManager(cfg, serviceDeps()); err == nil {
			server.Close()
			store.Close()
			t.Fatal("missing simulator reference accepted")
		}
	})
	t.Run("missing value", func(t *testing.T) {
		cfg := validManagerConfig(t)
		cfg.ChatGPTPlanSimulation = true
		cfg.SimulatorDeviceTokenEnv = "UNSET_SIMULATOR"
		if server, store, err := buildManager(cfg, serviceDeps()); err == nil {
			server.Close()
			store.Close()
			t.Fatal("missing simulator value accepted")
		}
	})
	invalid := map[string]string{
		"padded":       valid + "=",
		"standard":     "++ECAwQFBgcICQoLDA0ODxAREhMUFRYXGBkaGxwdHh8",
		"short":        "AAECAwQFBgcICQoLDA0ODxAREhMUFRYXGBkaGxwdHh",
		"long":         valid + "A",
		"noncanonical": "AAECAwQFBgcICQoLDA0ODxAREhMUFRYXGBkaGxwdHh9",
		"space":        " " + valid,
		"newline":      valid + "\n",
		"apikey":       "private-api-key",
		"manager":      strings.Repeat("t", 32),
	}
	for name, value := range invalid {
		t.Run(name, func(t *testing.T) {
			cfg := validManagerConfig(t)
			cfg.ChatGPTPlanSimulation = true
			cfg.SimulatorDeviceTokenEnv = "SIMULATOR"
			d := depsWith(map[string]string{"SIMULATOR": value})
			server, store, err := buildManager(cfg, d)
			if err == nil {
				server.Close()
				store.Close()
				t.Fatalf("invalid simulator token %q accepted", name)
			}
			if strings.Contains(err.Error(), value) && value != "" {
				t.Fatalf("error leaked simulator token: %v", err)
			}
		})
	}
	t.Run("duplicate api key reference", func(t *testing.T) {
		cfg := validManagerConfig(t)
		cfg.ChatGPTPlanSimulation = true
		cfg.SimulatorDeviceTokenEnv = "KEY"
		d := depsWith(map[string]string{"KEY": valid})
		if server, store, err := buildManager(cfg, d); err == nil {
			server.Close()
			store.Close()
			t.Fatal("simulator token equal to Envai API key accepted")
		}
	})
	t.Run("duplicate client token", func(t *testing.T) {
		cfg := validManagerConfig(t)
		cfg.ChatGPTPlanSimulation = true
		cfg.SimulatorDeviceTokenEnv = "SIMULATOR"
		d := depsWith(map[string]string{"CLIENT": valid})
		if server, store, err := buildManager(cfg, d); err == nil {
			server.Close()
			store.Close()
			t.Fatal("simulator token equal to client token accepted")
		}
	})
	t.Run("token without simulation", func(t *testing.T) {
		cfg := validManagerConfig(t)
		cfg.SimulatorDeviceTokenEnv = "SIMULATOR"
		if server, store, err := buildManager(cfg, serviceDeps()); err == nil {
			server.Close()
			store.Close()
			t.Fatal("simulator token without simulation accepted")
		}
	})
	t.Run("ordinary without simulation", func(t *testing.T) {
		cfg := validManagerConfig(t)
		server, store, err := buildManager(cfg, serviceDeps())
		if err != nil {
			t.Fatal(err)
		}
		server.Close()
		store.Close()
	})
	t.Run("valid", func(t *testing.T) {
		cfg := validManagerConfig(t)
		cfg.ChatGPTPlanSimulation = true
		cfg.SimulatorDeviceTokenEnv = "SIMULATOR"
		d := serviceDeps()
		server, store, err := buildManager(cfg, d)
		if err != nil {
			t.Fatal(err)
		}
		server.Close()
		store.Close()
		if strings.Contains(d.Stdout.(*bytes.Buffer).String(), valid) || strings.Contains(d.Stderr.(*bytes.Buffer).String(), valid) {
			t.Fatal("simulator token emitted")
		}
	})
}

func TestManagerPlanRelayRequiresAnAuthenticatedLocalWorkspace(t *testing.T) {
	for _, cfg := range []managerFileConfig{
		{ChatGPTPlanRelay: true},
		{ChatGPTPlanRelay: true, ChatGPTPlanEnabled: true},
		{ChatGPTPlanRelay: true, ChatGPTPlanEnabled: true, LocalFirstTeam: "trusted"},
		{ChatGPTPlanRelay: true, ChatGPTPlanEnabled: true, LocalWorkspace: "/workspace"},
	} {
		if _, err := validateManagerPlanConfig(&cfg, nil); err == nil || !strings.Contains(err.Error(), "chatgpt_plan_relay") {
			t.Fatalf("unconfigured relay admitted: %+v %v", cfg, err)
		}
	}
}

func TestManagerPlanLocalDelegationFinalResultRequiresWorkspace(t *testing.T) {
	for _, cfg := range []managerFileConfig{
		{LocalDelegationShareFinalResult: true},
		{LocalDelegationShareFinalResult: true, ChatGPTPlanEnabled: true, LocalFirstTeam: "trusted"},
		{LocalDelegationShareFinalResult: true, ChatGPTPlanEnabled: true, LocalWorkspace: "/workspace"},
	} {
		if _, err := validateManagerPlanConfig(&cfg, nil); err == nil || !strings.Contains(err.Error(), "local_delegation_share_final_result") {
			t.Fatalf("unconfigured final result admitted: %v", err)
		}
	}
}
