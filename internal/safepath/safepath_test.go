package safepath

import (
	"strings"
	"testing"
)

type pathInput struct {
	name string
	path string
}

func TestValidateAbsPathAndDir(t *testing.T) {
	t.Parallel()

	validPaths := []pathInput{
		{name: "valid clean directory path", path: "/home/app-alpha"},
		{name: "valid clean nested file path", path: "/opt/stacks/app/docker-compose.yml"},
	}
	for _, tc := range validPaths {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			assertErrMatch(t, ValidateAbsPath(tc.path, "test_path"), "")
			assertErrMatch(t, ValidateAbsDir(tc.path, "test_dir"), "")
		})
	}

	t.Run("root path allowed as abs path but rejected as dir", func(t *testing.T) {
		t.Parallel()
		assertErrMatch(t, ValidateAbsPath("/", "test_path"), "")
		assertErrMatch(t, ValidateAbsDir("/", "test_dir"), "must not be filesystem root")
	})

	bothInvalidGroups := []struct {
		wantErr string
		inputs  []pathInput
	}{
		{
			wantErr: "must not be empty",
			inputs: []pathInput{
				{name: "empty path rejected", path: ""},
			},
		},
		{
			wantErr: "must be an absolute path",
			inputs: []pathInput{
				{name: "relative path rejected", path: "home/app-alpha"},
			},
		},
		{
			wantErr: "must be a clean canonical path",
			inputs: []pathInput{
				{name: "trailing separator rejected", path: "/home/app-alpha/"},
				{name: "duplicate separators rejected", path: "/home//app-alpha"},
				{name: "dot component rejected", path: "/home/./app-alpha"},
				{name: "dotdot component rejected", path: "/home/other/../app-alpha"},
			},
		},
		{
			wantErr: "contains control character",
			inputs: []pathInput{
				{name: "NUL control char rejected", path: "/home/app\x00alpha"},
				{name: "newline control char rejected", path: "/home/app\nalpha"},
				{name: "carriage return control char rejected", path: "/home/app\ralpha"},
				{name: "tab control char rejected", path: "/home/app\talpha"},
			},
		},
	}

	for _, grp := range bothInvalidGroups {
		for _, tc := range grp.inputs {
			t.Run(tc.name, func(t *testing.T) {
				t.Parallel()
				assertErrMatch(t, ValidateAbsPath(tc.path, "test_path"), grp.wantErr)
				assertErrMatch(t, ValidateAbsDir(tc.path, "test_dir"), grp.wantErr)
			})
		}
	}
}

func TestValidateRelDir(t *testing.T) {
	t.Parallel()

	validPaths := []pathInput{
		{name: "valid relative directory", path: "app-alpha"},
		{name: "valid nested relative directory", path: "stacks/app-alpha"},
	}
	for _, tc := range validPaths {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			assertErrMatch(t, ValidateRelDir(tc.path, "test_rel_dir"), "")
		})
	}

	invalidGroups := []struct {
		wantErr string
		inputs  []pathInput
	}{
		{
			wantErr: "must not be empty",
			inputs: []pathInput{
				{name: "empty path rejected", path: ""},
			},
		},
		{
			wantErr: "must be a relative path inside its base directory",
			inputs: []pathInput{
				{name: "absolute path rejected", path: "/srv/app-alpha"},
				{name: "parent directory rejected", path: ".."},
				{name: "escaping path rejected", path: "../app-alpha"},
			},
		},
		{
			wantErr: "must name a subdirectory of its base directory",
			inputs: []pathInput{
				{name: "current directory rejected", path: "."},
			},
		},
		{
			wantErr: "must be a clean canonical path",
			inputs: []pathInput{
				{name: "dot component rejected", path: "./app-alpha"},
				{name: "internal dotdot component rejected", path: "stacks/../app-alpha"},
				{name: "trailing separator rejected", path: "app-alpha/"},
				{name: "duplicate separators rejected", path: "stacks//app-alpha"},
			},
		},
		{
			wantErr: "contains control character",
			inputs: []pathInput{
				{name: "NUL control char rejected", path: "app\x00alpha"},
				{name: "newline control char rejected", path: "app\nalpha"},
			},
		},
	}

	for _, grp := range invalidGroups {
		for _, tc := range grp.inputs {
			t.Run(tc.name, func(t *testing.T) {
				t.Parallel()
				assertErrMatch(t, ValidateRelDir(tc.path, "test_rel_dir"), grp.wantErr)
			})
		}
	}
}

func assertErrMatch(t *testing.T, err error, want string) {
	t.Helper()
	if want != "" {
		if err == nil || !strings.Contains(err.Error(), want) {
			t.Fatalf("expected error containing %q, got %v", want, err)
		}
		return
	}
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
}
