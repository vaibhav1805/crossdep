package readers

import (
	"context"
	"sort"
	"strings"
	"testing"

	"github.com/vaibhav1805/crossdep/internal/model"
	"github.com/vaibhav1805/crossdep/internal/scope"
)

// links runs one reader and returns "from->to[edge kind]" for each evidence row.
func links(t *testing.T, r Reader, sc *scope.Scope) []string {
	t.Helper()
	b, err := r.Read(context.Background(), sc)
	if err != nil {
		t.Fatal(err)
	}
	seen := map[string]bool{}
	for _, e := range b.Evidence {
		seen[e.From+"->"+e.To+"["+e.EdgeKind+"]"] = true
	}
	var out []string
	for k := range seen {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

func wantLinks(t *testing.T, got []string, want ...string) {
	t.Helper()
	sort.Strings(want)
	if strings.Join(got, " ") != strings.Join(want, " ") {
		t.Errorf("links:\n got  %v\n want %v", got, want)
	}
}

// Compose depends_on is start order unless the service is given the
// target's address or the target is a database, cache or broker (issue 6).
func TestComposeStartOrder(t *testing.T) {
	sc := setup(t, map[string]string{
		"compose.yaml": `services:
  frontend:
    image: demo/frontend
    depends_on: [cart, quote, redis]
    environment:
      - CART_ADDR
  frontend-proxy:
    image: demo/proxy
    depends_on: [frontend]
    environment:
      - GRAFANA_HOST
      - FRONTEND_PORT
      - LOCUST_WEB_HOST
  cart:
    image: demo/cart
  quote:
    image: demo/quote
  redis:
    image: redis:7
`,
		"compose.observability.yaml": "services:\n  grafana:\n    image: grafana/grafana\n",
	})
	got := links(t, Compose{}, sc)
	wantLinks(t, got,
		"frontend->cart[depends]",      // CART_ADDR names it
		"frontend->cart[network]",      // and is an address set outside the repo
		"frontend->quote[start-order]", // nothing else does
		"frontend->redis[depends]",     // a cache
		"frontend-proxy->frontend[depends]",
		"frontend-proxy->frontend[network]", // FRONTEND_PORT
		"frontend-proxy->grafana[network]",  // GRAFANA_HOST, defined in another compose file
	)
}

// The Aspire AppHost declares services, resources and references (issue 11).
func TestAspire(t *testing.T) {
	sc := setup(t, map[string]string{
		"src/Basket.API/Basket.API.csproj":     `<Project Sdk="Microsoft.NET.Sdk.Web"/>`,
		"src/Identity.API/Identity.API.csproj": `<Project Sdk="Microsoft.NET.Sdk.Web"/>`,
		"src/WebApp/WebApp.csproj":             `<Project Sdk="Microsoft.NET.Sdk.Web"/>`,
		"src/App.AppHost/App.AppHost.csproj":   `<Project Sdk="Aspire.AppHost.Sdk/9.0.0"/>`,
		"src/App.AppHost/AppHost.cs": `var builder = DistributedApplication.CreateBuilder(args);
builder.AddAzureContainerAppEnvironment("aca");
var redis = builder.AddRedis("redis");
var bus = builder.AddRabbitMQ("eventbus");
var pg = builder.AddPostgres("postgres");
var identityDb = pg.AddDatabase("identitydb"); // a database on that server
var identityApi = builder.AddProject<Projects.Identity_API>("identity-api")
    .WithReference(identityDb);
var identityEndpoint = identityApi.GetEndpoint("https");
var basketApi = builder.AddProject("basket-api", "../Basket.API")
    .WithReference(redis)
    .WithReference(bus).WaitFor(bus)
    .WithEnvironment("Identity__Url", identityEndpoint);
redis.WithParentRelationship(basketApi);
var webApp = builder.AddProject("webapp", "../WebApp")
    .WithReference(basketApi)
    .WaitFor(identityApi)
    .WithEnvironment("CallBackUrl", basketApi.GetEndpoint("http"));
builder.AddYarp("mobile-bff").ConfigureRoutes(basketApi, identityApi);
identityApi.WithEnvironment("WebAppClient", webApp.GetEndpoint("https"));
builder.Build().Run();
`,
	})
	if len(sc.NotServices) != 1 {
		t.Errorf("the AppHost is not a service: %v", sc.NotServices)
	}
	wantLinks(t, links(t, Aspire{}, sc),
		"Identity.API->postgres[database]",
		"Basket.API->redis[cache]",
		"Basket.API->eventbus[broker]",
		"Basket.API->Identity.API[http]",
		"WebApp->Basket.API[http]",
		"mobile-bff->Basket.API[http]",
		"mobile-bff->Identity.API[http]",
	)
	b, _ := Aspire{}.Read(context.Background(), sc)
	for _, f := range b.Services {
		if f.Name == "aca" {
			t.Errorf("a deployment environment is not a resource")
		}
	}
}

// A registry enum in a shared library names the services others call (issue 10).
func TestRegistryEnums(t *testing.T) {
	sc := setup(t, map[string]string{
		"lib/pom.xml": "<project><packaging>jar</packaging></project>",
		"lib/src/main/java/reg/Service.java": `package reg;
public enum Service {
	PERSISTENCE("store.persistence"),
	AUTH("store.auth"),
	WEBUI("store.webui");
	private String name;
}`,
		"lib/src/main/java/reg/Colour.java": `public enum Colour { RED("red"), BLUE("blue"); }`,
		"store.persistence/Dockerfile":      "FROM tomcat\n",
		"store.auth/Dockerfile":             "FROM tomcat\n",
		"store.webui/Dockerfile":            "FROM tomcat\n",
		"store.auth/src/main/java/Auth.java": `class Auth {
  void a() { Tracing.init(Service.AUTH.getServiceName()); get(Service.PERSISTENCE, "users"); }
}`,
		"store.webui/src/main/java/Web.java":     `class Web { void w() { call(Service.AUTH); call(Service.PERSISTENCE); Colour c = Colour.RED; } }`,
		"store.webui/src/test/java/WebTest.java": `class T { void t() { call(Service.WEBUI); } }`,
	})
	wantLinks(t, links(t, RegistryEnums{}, sc),
		"store.auth->store.persistence[network]",
		"store.webui->store.auth[network]",
		"store.webui->store.persistence[network]",
	)
}

// Spring Cloud clients use the repo's Eureka and config server (PetClinic).
func TestSpringCloud(t *testing.T) {
	sc := setup(t, map[string]string{
		"config-server/pom.xml":    "<artifactId>spring-cloud-config-server</artifactId>\n<artifactId>spring-boot-maven-plugin</artifactId>",
		"discovery-server/pom.xml": "<artifactId>spring-cloud-starter-config</artifactId>\n<artifactId>spring-cloud-starter-netflix-eureka-server</artifactId>\n<artifactId>spring-boot-maven-plugin</artifactId>",
		"vets-service/pom.xml":     "<artifactId>spring-cloud-starter-config</artifactId>\n<artifactId>spring-cloud-starter-netflix-eureka-client</artifactId>\n<artifactId>spring-boot-maven-plugin</artifactId>",
	})
	wantLinks(t, links(t, SpringCloud{}, sc),
		"discovery-server->config-server[http]",
		"vets-service->config-server[http]",
		"vets-service->discovery-server[http]",
	)
}

var _ = model.EdgeStartOrder

// A graph link out of a build file (an all-in-one image's pom listing every
// service's war, as in TeaStore) is packaging, not a call.
func TestBuildFileLinksAreNotCalls(t *testing.T) {
	for f, want := range map[string]bool{
		"utilities/all/pom.xml": true, "a/build.gradle.kts": true, "src/Basket.API/Basket.API.csproj": true,
		"web/package.json": true, "a/Main.java": false, "a/config.xml": false,
	} {
		if got := buildFile(f); got != want {
			t.Errorf("buildFile(%q) = %v, want %v", f, got, want)
		}
	}
}
