package readers

import (
	"context"
	"fmt"
	"path/filepath"
	"regexp"
	"sort"
	"strings"

	"github.com/vaibhav1805/crossdep/internal/model"
	"github.com/vaibhav1805/crossdep/internal/scope"
)

// SpringCloud links Spring Cloud clients to the registry and config server
// of the same repo, read from each service's build file. A service that
// depends on spring-cloud-starter-netflix-eureka-client registers with and
// looks up services through the folder whose build file has
// spring-cloud-starter-netflix-eureka-server; spring-cloud-starter-config
// fetches its settings from the spring-cloud-config-server folder. The
// addresses usually live in a config repo outside the scan or in
// localhost defaults, so the libraries are the evidence. Only a repo with
// exactly one server of a kind gets edges.
type SpringCloud struct{}

func (SpringCloud) Name() string { return "spring-cloud" }

const confSpringCloud = 0.6

type springRole struct {
	server, client *regexp.Regexp
	what           string
}

var springRoles = []springRole{
	{regexp.MustCompile(`spring-cloud-starter-netflix-eureka-server\b`), regexp.MustCompile(`spring-cloud-starter-netflix-eureka-client\b`), "Eureka registry"},
	{regexp.MustCompile(`spring-cloud-config-server\b`), regexp.MustCompile(`spring-cloud-(starter-config|config-client)\b`), "config server"},
}

func (SpringCloud) Read(ctx context.Context, sc *scope.Scope) (*model.Batch, error) {
	b := &model.Batch{}
	type use struct {
		svc  *scope.Service
		file scope.File
		line int
	}
	servers := make([]map[*scope.Root][]use, len(springRoles))
	clients := make([][]use, len(springRoles))
	for i := range servers {
		servers[i] = map[*scope.Root][]use{}
	}
	for _, f := range sc.Files {
		if ctx.Err() != nil {
			return b, ctx.Err()
		}
		base := filepath.Base(f.Abs)
		if base != "pom.xml" && base != "build.gradle" && base != "build.gradle.kts" {
			continue
		}
		s := sc.ServiceByDir(filepath.Dir(f.Abs))
		if s == nil {
			continue
		}
		data, err := sc.Read(f)
		if err != nil {
			continue
		}
		lines := splitLines(data)
		for i, r := range springRoles {
			for n, l := range lines {
				if r.server.MatchString(l) {
					servers[i][f.Root] = append(servers[i][f.Root], use{s, f, n + 1})
					break
				}
			}
			for n, l := range lines {
				if r.client.MatchString(l) && !strings.Contains(l, "<!--") {
					clients[i] = append(clients[i], use{s, f, n + 1})
					break
				}
			}
		}
	}
	for i, r := range springRoles {
		for _, c := range clients[i] {
			srv := servers[i][c.file.Root]
			if len(srv) != 1 || srv[0].svc == c.svc {
				continue
			}
			b.Evidence = append(b.Evidence, model.Evidence{From: c.svc.Name, To: srv[0].svc.Name, ToKind: model.KindService,
				EdgeKind: model.EdgeHTTP, Kind: model.Inferred, Reader: "spring-cloud", Source: relSource(c.file), Line: c.line,
				Commit: c.file.Root.Commit, Confidence: confSpringCloud,
				Detail: fmt.Sprintf("%s client; %s is the repo's %s (%s:%d)", r.what, srv[0].svc.Name, r.what, relSource(srv[0].file), srv[0].line)})
		}
	}
	sort.SliceStable(b.Evidence, func(i, j int) bool { return b.Evidence[i].Source < b.Evidence[j].Source })
	return b, nil
}
