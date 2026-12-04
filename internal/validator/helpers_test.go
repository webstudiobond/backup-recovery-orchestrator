package validator

import (
	"context"
	"errors"

	"github.com/webstudiobond/backup-recovery-orchestrator/internal/config"
)

func validTestGlobalConfig() config.GlobalConfig {
	return config.GlobalConfig{
		BackupRoot:        "/var/backups",
		MaxArchiveGB:      config.DefaultMaxArchiveGB,
		MaxUncompressedGB: config.DefaultMaxUncompressedGB,
		ZstdLevel:         3,
		Timezone:          config.TimezoneUTC,
		LVM: config.LVMConfig{
			VGName:       "vg_system",
			LVName:       "lv_system",
			SnapshotName: "snap_system",
			SnapshotSize: "10G",
			MountPoint:   "/mnt/snap_point",
		},
		Retention: config.RetentionConfig{
			LocalCount:  1,
			RemoteCount: 1,
		},
	}
}

func validTestStackConfig() config.StackConfig {
	return config.StackConfig{
		Name:        "service_stack",
		User:        config.UserConfig{Name: "app_deployer", UID: 1001, GID: 1001},
		StackDir:    "/opt/service",
		ComposeFile: "/opt/service/docker-compose.yml",
		ZstdLevel:   3,
		LVM: config.LVMConfig{
			VGName:       "vg_srv",
			LVName:       "lv_srv",
			SnapshotName: "snap_srv",
			SnapshotSize: "12G",
			MountPoint:   "/mnt/srv_snap",
		},
		Retention: config.RetentionConfig{
			LocalCount:  2,
			RemoteCount: 2,
		},
		Destinations: []string{"main_target"},
	}
}

func mockValidLoadGlobal(_ context.Context) (config.GlobalConfig, error) {
	global := validTestGlobalConfig()
	global.MaxArchiveGB = 300
	global.MaxUncompressedGB = 300
	return global, nil
}

func mockInvalidLoadGlobal(_ context.Context) (config.GlobalConfig, error) {
	global := validTestGlobalConfig()
	global.MaxArchiveGB = 0
	return global, nil
}

func mockFailingLoadGlobal(_ context.Context) (config.GlobalConfig, error) {
	return config.GlobalConfig{}, errors.New("simulated global load error")
}

func mockFailingLoadBundle(_ context.Context, _ *config.GlobalConfig) (config.Bundle, error) {
	return config.Bundle{}, errors.New("simulated bundle load error")
}

func mockValidLoadBundle(_ context.Context, global *config.GlobalConfig) (config.Bundle, error) {
	st := validTestStackConfig()
	st.Destinations = nil
	return config.Bundle{
		Global: *global,
		Stacks: []config.StackConfig{st},
	}, nil
}

func mockInvalidStackLoadBundle(_ context.Context, global *config.GlobalConfig) (config.Bundle, error) {
	st := validTestStackConfig()
	st.Destinations = nil
	st.ZstdLevel = 99
	return config.Bundle{
		Global: *global,
		Stacks: []config.StackConfig{st},
	}, nil
}

func mockInvalidProxyLoadBundle(_ context.Context, global *config.GlobalConfig) (config.Bundle, error) {
	proxyGlobal := *global
	proxyGlobal.ReverseProxyStack = "proxy-stack"
	proxyStack := validTestStackConfig()
	proxyStack.Name = "proxy-stack"
	proxyStack.Destinations = nil
	proxyStack.ReverseProxyProvider = &config.ReverseProxyProviderConfig{
		Type:        "angie",
		ServiceName: "edge",
		CertsDir:    "data/certs",
		DomainsDir:  "data/conf.d/domains",
	}
	proxyStack.ReverseProxy = config.StackReverseProxyConfig{
		DomainConfs: []string{"site.example.com.conf"},
	}
	return config.Bundle{
		Global: proxyGlobal,
		Stacks: []config.StackConfig{proxyStack},
	}, nil
}
