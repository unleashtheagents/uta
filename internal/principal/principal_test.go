package principal

import "testing"

func probe(env map[string]string, git, osUser string) Probe {
	return Probe{
		LookupEnv: func(k string) (string, bool) { v, ok := env[k]; return v, ok },
		GitEmail:  func() string { return git },
		OSUser:    func() string { return osUser },
	}
}

func TestResolve(t *testing.T) {
	tests := []struct {
		name   string
		env    map[string]string
		git    string
		osUser string
		want   Principal
	}{
		{"declared wins over everything", map[string]string{EnvVar: "  svc-release  "}, "dev@example.com", "dev@host",
			Principal{ID: "svc-release", Source: SourceEnv, Surface: SurfaceCLI}},
		{"git address when nothing is declared", nil, "dev@example.com\n", "dev@host",
			Principal{ID: "dev@example.com", Source: SourceGit, Surface: SurfaceCLI}},
		{"operating-system user as the last resort", nil, "", "dev@host",
			Principal{ID: "dev@host", Source: SourceOS, Surface: SurfaceCLI}},
		{"set but empty withholds, and git is not consulted", map[string]string{EnvVar: ""}, "dev@example.com", "dev@host",
			Principal{Source: SourceWithheld, Surface: SurfaceCLI}},
		{"nothing known", nil, "", "",
			Principal{Surface: SurfaceCLI}},
		{"CI surface", map[string]string{"CI": "true", EnvVar: "release-bot"}, "", "",
			Principal{ID: "release-bot", Source: SourceEnv, Surface: SurfaceCI}},
		{"CI=false is not CI", map[string]string{"CI": "false"}, "dev@example.com", "",
			Principal{ID: "dev@example.com", Source: SourceGit, Surface: SurfaceCLI}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := Resolve(probe(tc.env, tc.git, tc.osUser)); got != tc.want {
				t.Errorf("Resolve = %+v, want %+v", got, tc.want)
			}
		})
	}
}

func TestResolve_NilProbesAreSkipped(t *testing.T) {
	got := Resolve(Probe{LookupEnv: func(string) (string, bool) { return "", false }})
	if got != (Principal{Surface: SurfaceCLI}) {
		t.Errorf("Resolve = %+v", got)
	}
}

func TestDefault_AnswersWithoutGit(t *testing.T) {
	t.Setenv(EnvVar, "tester")
	got := Default(t.TempDir())
	if got.ID != "tester" || got.Source != SourceEnv {
		t.Errorf("Default = %+v", got)
	}
}
