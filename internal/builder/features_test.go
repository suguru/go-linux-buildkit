package builder

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/suguru/go-linux-buildkit/internal/oci"
)

func file(t *testing.T, out, name, want string) tar.Header {
	t.Helper()
	image, err := oci.New(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if err = image.Import(out); err != nil {
		t.Fatal(err)
	}
	var header tar.Header
	err = image.ReadFile(name, func(h *tar.Header, r io.Reader) error {
		header = *h
		data, err := io.ReadAll(r)
		if string(data) != want {
			t.Errorf("%s: got %q want %q", name, data, want)
		}
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	return header
}

func TestCopyTreeAndStageConfig(t *testing.T) {
	opt := Options{Context: t.TempDir(), BuildArgs: map[string]string{"BASE": "scratch", "ROOT": "/site"}}
	if err := os.MkdirAll(filepath.Join(opt.Context, "src/sub"), 0755); err != nil {
		t.Fatal(err)
	}
	write(t, opt.Context, "src/sub/file", []byte("content"))
	write(t, opt.Context, "src/sub/private", []byte("hidden"))
	write(t, opt.Context, ".dockerignore", []byte("**/private\n"))
	write(t, opt.Context, "go.mod", []byte("module"))
	write(t, opt.Context, "go.sum", []byte("sum"))
	out := build(t, opt, `ARG BASE=missing
FROM ${BASE} AS compile
ARG ROOT=/default
ENV DIR=$ROOT
WORKDIR ${DIR}
COPY go.* ./
COPY src ./data/
COPY <<EOF1 info
path=$DIR
EOF1
FROM scratch
COPY --from=compile --chmod=0750 --chown=12:34 /site /result
LABEL title="test image" version=1
EXPOSE 80 53/udp
VOLUME ["/data"]
STOPSIGNAL SIGTERM
USER 12:34
SHELL ["/bin/ash","-c"]
CMD echo ok
ENTRYPOINT echo start`)
	_, img := verify(t, out)
	c := img.Config
	if c.Labels["title"] != "test image" || c.Labels["version"] != "1" || len(c.Volumes) != 1 || len(c.ExposedPorts) != 2 || c.User != "12:34" || c.StopSignal != "SIGTERM" || !slices.Equal(c.Cmd, []string{"/bin/ash", "-c", "echo ok"}) || !slices.Equal(c.Entrypoint, []string{"/bin/ash", "-c", "echo start"}) {
		t.Fatalf("config %+v", c)
	}
	for name, want := range map[string]string{"data/sub/file": "content", "info": "path=/site\n", "go.mod": "module", "go.sum": "sum"} {
		h := file(t, out, "result/"+name, want)
		if h.Mode != 0750 || h.Uid != 12 || h.Gid != 34 {
			t.Fatal(h)
		}
	}
	l, err := oci.New(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if err = l.Import(out); err != nil {
		t.Fatal(err)
	}
	if l.Paths["result/data/sub/private"] != 0 {
		t.Fatal("copied excluded file")
	}
}

func TestRunCacheAndArguments(t *testing.T) {
	var log bytes.Buffer
	opt := Options{Context: t.TempDir(), CacheDir: t.TempDir(), BuildArgs: map[string]string{"VALUE": "one"}, Stdout: &log}
	write(t, opt.Context, "busybox", busybox(t))
	recipe := `FROM scratch
COPY busybox /bin/sh
ARG VALUE
SHELL ["/bin/sh","-ec"]
RUN <<EOF1
echo ran
echo "$VALUE" > /out
EOF1
`
	for _, value := range []string{"one", "one", "two"} {
		opt.BuildArgs["VALUE"] = value
		out := build(t, opt, recipe)
		file(t, out, "out", value+"\n")
		_, c := verify(t, out)
		if len(c.Config.Env) != 0 {
			t.Fatal("leaked ARG")
		}
	}
	if log.String() != "ran\nran\n" {
		t.Fatalf("cache missed or stale: %q", log.String())
	}
}

func TestRunMounts(t *testing.T) {
	opt := Options{Context: t.TempDir(), CacheDir: t.TempDir(), Secrets: map[string][]byte{"token": []byte("test-secret\n")}}
	write(t, opt.Context, "busybox", busybox(t))
	write(t, opt.Context, "input", []byte("message\n"))
	write(t, opt.Context, ".dockerignore", []byte("ignored\n"))
	write(t, opt.Context, "ignored", []byte("ignored"))
	out := build(t, opt, `FROM scratch
COPY busybox /bin/sh
RUN --mount=type=cache,target=/cache --mount=type=bind,target=/src --mount=type=secret,id=token,required read token < /run/secrets/token && test "$token" = test-secret && test ! -e /src/ignored && read msg < /src/input && echo "$msg" > /cache/result
RUN --mount=type=cache,target=/cache read msg < /cache/result && echo "$msg" > /out
`)
	file(t, out, "out", "message\n")
	m, _ := verify(t, out)
	if len(m.Layers) != 2 {
		t.Fatalf("unexpected mounted files in layers %v", m.Layers)
	}
}

func TestAddArchiveAndRejectTraversal(t *testing.T) {
	opt := Options{Context: t.TempDir()}
	archive := func(name string) {
		var b bytes.Buffer
		gz := gzip.NewWriter(&b)
		tw := tar.NewWriter(gz)
		if err := tw.WriteHeader(&tar.Header{Name: name, Mode: 0640, Size: 2, Typeflag: tar.TypeReg}); err != nil {
			t.Fatal(err)
		}
		if _, err := tw.Write([]byte("ok")); err != nil {
			t.Fatal(err)
		}
		if err := tw.Close(); err != nil {
			t.Fatal(err)
		}
		if err := gz.Close(); err != nil {
			t.Fatal(err)
		}
		write(t, opt.Context, "archive", b.Bytes())
	}
	archive("sub/file")
	out := build(t, opt, "FROM scratch\nADD archive /opt\n")
	file(t, out, "opt/sub/file", "ok")
	archive("../escape")
	opt.Output = filepath.Join(t.TempDir(), "image")
	if _, err := Build(t.Context(), opt); err == nil || !strings.Contains(err.Error(), "Dockerfile:2") {
		t.Fatalf("unsafe ADD: %v", err)
	}
}

func TestRunAsUser(t *testing.T) {
	var output bytes.Buffer
	opt := Options{Context: t.TempDir(), Stdout: &output}
	write(t, opt.Context, "busybox", busybox(t))
	build(t, opt, `FROM scratch
COPY busybox /bin/id
USER 123:456
RUN ["/bin/id","-u"]`)
	if output.String() != "123\n" {
		t.Fatalf("uid %q", output.String())
	}
}

func TestNetworkOptIn(t *testing.T) {
	opt := Options{Context: t.TempDir()}
	write(t, opt.Context, "busybox", busybox(t))
	for _, enabled := range []bool{false, true} {
		opt.Network = enabled
		var log bytes.Buffer
		opt.Stdout = &log
		build(t, opt, `FROM scratch
COPY busybox /bin/sh
RUN echo /sys/class/net/*`)
		if strings.Contains(log.String(), "eth0") != enabled {
			t.Fatalf("network=%t interfaces %s", enabled, log.String())
		}
	}
}

func TestCopyCacheUsesFileContents(t *testing.T) {
	opt := Options{Context: t.TempDir(), CacheDir: t.TempDir()}
	write(t, opt.Context, ".dockerignore", []byte("ignored\nDockerfile\n"))
	write(t, opt.Context, "ignored", []byte("hidden"))
	recipe := "FROM scratch\nWORKDIR /data\nCOPY . ./\n"
	write(t, opt.Context, "input", []byte("one"))
	info, err := os.Stat(filepath.Join(opt.Context, "input"))
	if err != nil {
		t.Fatal(err)
	}
	for _, value := range []string{"one", "one", "two"} {
		write(t, opt.Context, "input", []byte(value))
		if err := os.Chtimes(filepath.Join(opt.Context, "input"), info.ModTime(), info.ModTime()); err != nil {
			t.Fatal(err)
		}
		out := build(t, opt, recipe)
		file(t, out, "data/input", value)
	}
	entries, err := os.ReadDir(filepath.Join(opt.CacheDir, "copies"))
	if err != nil || len(entries) != 2 {
		t.Fatalf("cache entries %v: %v", entries, err)
	}
}

func TestInvalidFeaturesDoNotPublish(t *testing.T) {
	opt := Options{Context: t.TempDir(), Output: filepath.Join(t.TempDir(), "image")}
	write(t, opt.Context, "a", []byte("a"))
	write(t, opt.Context, "b", []byte("b"))
	for _, line := range []string{
		"COPY a b /file", "COPY --chmod=999 a /file", "COPY --chown=missing a /file", "COPY a /.wh.hidden", "COPY a /dir/.wh.name/file",
		"EXPOSE 65536", "VOLUME relative", "ADD https://example.org/file /file",
		"RUN --mount=type=secret,id=missing,required echo test", "RUN --mount=type=bind,source=../escape,target=/in true",
	} {
		write(t, opt.Context, "Dockerfile", []byte("FROM scratch\n"+line))
		if _, err := Build(t.Context(), opt); err == nil || !strings.Contains(err.Error(), "Dockerfile:2") {
			t.Errorf("%s: %v", line, err)
		}
		if _, err := os.Stat(opt.Output); !os.IsNotExist(err) {
			t.Fatalf("published invalid step %s", line)
		}
	}
}

func TestRejectsInvalidPrivateHosts(t *testing.T) {
	for _, tc := range []struct {
		host    string
		network bool
		want    string
	}{
		{"github.com", false, "require network"},
		{"", true, "invalid private host"},
		{"*", true, "invalid private host"},
		{"*.github.com", true, "invalid private host"},
		{"github.*", true, "invalid private host"},
		{"100.110.233.56", true, "invalid private host"},
		{"100.64.0.0/10", true, "invalid private host"},
		{"::1", true, "invalid private host"},
		{"github.com:443", true, "invalid private host"},
		{"https://github.com", true, "invalid private host"},
	} {
		_, err := Build(t.Context(), Options{
			Context: t.TempDir(), Output: filepath.Join(t.TempDir(), "image"),
			Network: tc.network, AllowPrivateHosts: []string{tc.host},
		})
		if err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("host %q: expected %q, got %v", tc.host, tc.want, err)
		}
	}
	if !validHost("release-assets.githubusercontent.com") || !validHost("build_cache") {
		t.Error("rejected a valid hostname")
	}
}

// resolveTo answers every A query with ip, as DNS behind a VPN can.
func resolveTo(t *testing.T, ip net.IP) {
	t.Helper()
	dns, err := net.ListenPacket("udp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	old := net.DefaultResolver
	net.DefaultResolver = &net.Resolver{PreferGo: true, Dial: func(ctx context.Context, _, _ string) (net.Conn, error) {
		return new(net.Dialer).DialContext(ctx, "udp4", dns.LocalAddr().String())
	}}
	t.Cleanup(func() { net.DefaultResolver = old; dns.Close() })
	go func() {
		buf := make([]byte, 1500)
		for {
			n, from, err := dns.ReadFrom(buf)
			if err != nil {
				return
			}
			// Echo the ID and question, then point one A record at its name.
			end := 12
			for end < n && buf[end] != 0 {
				end += int(buf[end]) + 1
			}
			end += 5
			if end > n {
				continue
			}
			reply := slices.Concat(buf[:2], []byte{0x81, 0x80, 0, 1, 0, 1, 0, 0, 0, 0}, buf[12:end],
				[]byte{0xc0, 12, 0, 1, 0, 1, 0, 0, 0, 60, 0, 4}, ip.To4())
			dns.WriteTo(reply, from)
		}
	}()
}

func TestAllowPrivateHosts(t *testing.T) {
	const host = "private.example"
	addrs, err := net.InterfaceAddrs()
	if err != nil {
		t.Fatal(err)
	}
	var ip net.IP
	for _, addr := range addrs {
		if n, ok := addr.(*net.IPNet); ok && n.IP.To4() != nil && n.IP.IsPrivate() {
			ip = n.IP
			break
		}
	}
	if ip == nil {
		t.Skip("no private IPv4 address on this host")
	}
	l, err := net.Listen("tcp4", net.JoinHostPort(ip.String(), "0"))
	if err != nil {
		t.Fatal(err)
	}
	resolveTo(t, ip)
	server := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { io.WriteString(w, "reached") })}
	go server.Serve(l)
	defer server.Close()
	opt := Options{Context: t.TempDir(), Network: true}
	write(t, opt.Context, "busybox", busybox(t))
	for _, tc := range []struct {
		hosts []string
		flag  string
		want  bool
	}{
		{nil, "", false},
		{[]string{"other.example"}, "", false},
		{[]string{host}, "", true},
		{[]string{host}, "--network=none ", false},
	} {
		opt.AllowPrivateHosts = tc.hosts
		var log bytes.Buffer
		opt.Stdout = &log
		build(t, opt, fmt.Sprintf("FROM scratch\nCOPY busybox /bin/sh\nCOPY busybox /bin/wget\nRUN %s/bin/wget -T 5 -qO- http://%s/ || echo refused", tc.flag, net.JoinHostPort(host, fmt.Sprint(l.Addr().(*net.TCPAddr).Port))))
		if got := strings.Contains(log.String(), "reached"); got != tc.want {
			t.Errorf("hosts=%v flag=%q reached=%t, log %s", tc.hosts, tc.flag, got, log.String())
		}
	}
}
