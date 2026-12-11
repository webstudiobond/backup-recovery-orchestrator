package cmdexec

import (
	"bytes"
	"context"
	"os"
	"slices"
	"strings"
	"testing"
)

func TestOSRunnerRunAndOutput(t *testing.T) {
	t.Parallel()

	runner := OSRunner{}
	ctx := context.Background()

	cases := []struct {
		name  string
		asOut bool
	}{
		{name: "Run captures stdout", asOut: false},
		{name: "Output returns stdout", asOut: true},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			spec := Spec{
				Name: "tar",
				Args: []string{"--version"},
			}

			var outStr string
			if tc.asOut {
				out, err := runner.Output(ctx, &spec)
				if err != nil {
					t.Fatalf("unexpected error in Output: %v", err)
				}
				outStr = string(out)
			} else {
				var stdout bytes.Buffer
				spec.Stdout = &stdout
				if err := runner.Run(ctx, &spec); err != nil {
					t.Fatalf("unexpected error in Run: %v", err)
				}
				outStr = stdout.String()
			}

			if !strings.Contains(strings.ToLower(outStr), "tar") {
				t.Fatalf("expected tar version output, got %q", outStr)
			}
		})
	}
}

func TestBuildCommandPassesDirectoryDescriptor(t *testing.T) {
	t.Parallel()

	stackDir, err := os.Open(t.TempDir())
	if err != nil {
		t.Fatalf("open directory: %v", err)
	}
	t.Cleanup(func() {
		if closeErr := stackDir.Close(); closeErr != nil {
			t.Errorf("close directory: %v", closeErr)
		}
	})

	cmd, err := buildCommand(context.Background(), &Spec{
		Name:   BinTar,
		Args:   []string{"-C", ChildDirPath, "."},
		DirFD:  stackDir,
		Stdout: &bytes.Buffer{},
	})
	if err != nil {
		t.Fatalf("build command: %v", err)
	}
	if len(cmd.ExtraFiles) != 1 || cmd.ExtraFiles[0] != stackDir {
		t.Fatalf("expected the directory descriptor to be inherited by the child, got %+v", cmd.ExtraFiles)
	}
	if !slices.Equal(cmd.Args, []string{BinTar, "-C", ChildDirPath, "."}) {
		t.Fatalf("expected tar to read the child path, got %q", cmd.Args)
	}
	if cmd.ExtraFiles[0].Fd() != stackDir.Fd() {
		t.Fatal("expected the child to receive the very descriptor that was verified")
	}
	if ChildDirPath != "/proc/self/fd/3" {
		t.Fatalf("expected the descriptor to follow the standard streams, got %q", ChildDirPath)
	}

	plain, err := buildCommand(context.Background(), &Spec{Name: BinTar})
	if err != nil {
		t.Fatalf("build command without descriptor: %v", err)
	}
	if len(plain.ExtraFiles) != 0 {
		t.Fatalf("expected no inherited descriptor without DirFD, got %+v", plain.ExtraFiles)
	}
}

func TestOSRunnerErrors(t *testing.T) {
	t.Parallel()

	canceledCtx, cancel := context.WithCancel(context.Background())
	cancel()

	runner := OSRunner{}

	cases := []struct {
		ctx         context.Context
		spec        *Spec
		name        string
		errContains string
	}{
		{
			ctx:         context.Background(),
			spec:        nil,
			name:        "nil spec",
			errContains: "must not be empty",
		},
		{
			ctx:         context.Background(),
			spec:        &Spec{Name: ""},
			name:        "empty command name",
			errContains: "must not be empty",
		},
		{
			ctx:         context.Background(),
			spec:        &Spec{Name: "sh", Args: []string{"-c", "echo blocked"}},
			name:        "disallowed executable",
			errContains: "not in allowlist",
		},
		{
			ctx:         canceledCtx,
			spec:        &Spec{Name: "docker", Args: []string{"version"}},
			name:        "canceled context",
			errContains: "context canceled",
		},
		{
			ctx:         context.Background(),
			spec:        &Spec{Name: "tar", Args: []string{"-tf", "/nonexistent-bro-test-archive.tar"}},
			name:        "non-zero exit includes stderr",
			errContains: "failed",
		},
		{
			ctx: context.Background(),
			spec: &Spec{
				Name:   "zstd",
				Args:   []string{"-t", "/nonexistent-custom-stderr-archive.zst"},
				Stderr: &bytes.Buffer{},
				Env:    []string{"TEST_ENV_VAR=1"},
			},
			name:        "custom stderr and env with non-zero exit",
			errContains: "failed",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			if err := runner.Run(tc.ctx, tc.spec); err == nil || !strings.Contains(err.Error(), tc.errContains) {
				t.Fatalf("expected Run error containing %q for %s, got %v", tc.errContains, tc.name, err)
			}
			if _, err := runner.Output(tc.ctx, tc.spec); err == nil || !strings.Contains(err.Error(), tc.errContains) {
				t.Fatalf("expected Output error containing %q for %s, got %v", tc.errContains, tc.name, err)
			}
		})
	}
}
