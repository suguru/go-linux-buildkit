package dockerfile

import (
	"slices"
	"strings"
	"testing"
)

func TestParseCommandForms(t *testing.T) {
	steps, err := Parse([]byte(`FROM scratch
ENV MESSAGE="hello world"
RUN echo "$MESSAGE"
RUN ["echo","$MESSAGE"]
ENTRYPOINT ["/bin/sh"]
CMD ["-c","true"]`))
	if err != nil {
		t.Fatal(err)
	}
	for i, want := range [][]string{{"scratch"}, {"MESSAGE=hello world"}, {"/bin/sh", "-c", `echo "$MESSAGE"`}, {"echo", "$MESSAGE"}, {"/bin/sh"}, {"-c", "true"}} {
		if err := steps[i].Resolve(Env{}, nil); err != nil {
			t.Fatal(err)
		}
		if !slices.Equal(steps[i].Args, want) {
			t.Fatalf("got %q want %q", steps[i].Args, want)
		}
	}
}

func TestRejectUnsupportedInstructions(t *testing.T) {
	for _, line := range []string{"FROM scratch AS scratch", "COPY x", "COPY ../secret /x", "COPY --from=a x /x", "RUN --security=insecure echo ok", "ARG", "SHELL echo", "HEALTHCHECK bad", "ADD foo", "COPY --invalid . /app"} {
		if _, err := Parse([]byte("FROM scratch\n" + line)); err == nil || !strings.Contains(err.Error(), "Dockerfile:2") {
			t.Errorf("%q returned %v", line, err)
		}
	}
}

func TestRejectInvalidStageReferences(t *testing.T) {
	for _, line := range []string{"FROM scratch AS Build", "COPY --from=1 /x /x", "COPY --from=current /x /x", "COPY --from= /x /x", "COPY --from=build /../x /x", "COPY --from=0 --unknown=0 /x /x", "COPY --from=later /x /x"} {
		if _, err := Parse([]byte("FROM scratch AS build\nFROM scratch AS current\n" + line + "\nFROM scratch AS later")); err == nil || !strings.Contains(err.Error(), "Dockerfile:3") {
			t.Errorf("%q returned %v", line, err)
		}
	}
}

func TestDirectivesAndPlatform(t *testing.T) {
	for _, recipe := range []string{
		"# syntax=custom/frontend:1\nFROM scratch",
		"# check=error=true\nFROM scratch AS BadCase",
		"# check=invalid=true\nFROM scratch",
		"FROM --platform=linux/amd64 scratch",
		"FROM scratch\nRUN --device=missing,required true",
		"FROM scratch\nRUN --network=host true",
		"FROM scratch\nONBUILD FROM scratch",
	} {
		if _, err := Parse([]byte(recipe)); err == nil {
			t.Errorf("accepted %s", recipe)
		}
	}
	if _, err := Parse([]byte("# syntax=docker/dockerfile:1.20\n# check=skip=StageNameCasing;error=true\nFROM --platform=$TARGETPLATFORM scratch AS BadCase")); err != nil {
		t.Fatal(err)
	}
}
