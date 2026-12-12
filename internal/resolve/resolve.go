// Package resolve turns raw strings found in config into dependency targets
// and normalises names so the same service matches under different spellings.
package resolve

import (
	"net"
	"net/url"
	"regexp"
	"strconv"
	"strings"

	"github.com/vaibhav1805/crossdep/internal/model"
)

// Normalize gives the canonical spelling used for alias lookups.
func Normalize(s string) string {
	s = strings.TrimSpace(strings.ToLower(s))
	if strings.HasPrefix(s, "@") { // npm scope: @acme/orders -> orders
		if i := strings.Index(s, "/"); i > 0 {
			s = s[i+1:]
		}
	}
	s = strings.NewReplacer("_", "-", " ", "-").Replace(s)
	return strings.Trim(s, "-/")
}

var fuzzySuffixes = []string{"-service", "-svc", "-api", "-server", "-srv", "-app", "-backend", "-worker", "-deployment"}

// FuzzyKey strips common suffixes so "orders-svc" and "orders-api" meet.
func FuzzyKey(s string) string {
	s = Normalize(s)
	changed := true
	for changed {
		changed = false
		for _, suf := range fuzzySuffixes {
			if strings.HasSuffix(s, suf) && len(s) > len(suf) {
				s = strings.TrimSuffix(s, suf)
				changed = true
			}
		}
	}
	return s
}

var nonAlnum = regexp.MustCompile(`[^a-z0-9]+`)

// CompactKey reduces a name to letters and digits and strips a trailing
// service-ish word, so "CartService", "cart-service" and "cartservice" meet.
func CompactKey(s string) string {
	s = nonAlnum.ReplaceAllString(strings.ToLower(s), "")
	for _, suf := range []string{"service", "svc", "server", "api"} {
		if strings.HasSuffix(s, suf) && len(s) > len(suf) {
			return strings.TrimSuffix(s, suf)
		}
	}
	return s
}

var secretKey = regexp.MustCompile(`(?i)(pass(word|wd)?|secret|token|api[-_]?key|private[-_]?key|credential|access[-_]?key|auth[-_]?key|signing|salt|session[-_]?key|client[-_]?id)`)

// IsSecretKey reports whether a config key probably holds a secret. Values of
// such keys are never read into the store.
func IsSecretKey(key string) bool { return secretKey.MatchString(key) }

// Target is one dependency target found in a config value.
type Target struct {
	Name     string // host, topic or service name, never with credentials
	EdgeKind string
	ToKind   string
	Detail   string
}

var schemeKinds = map[string][2]string{
	"http": {model.EdgeHTTP, model.KindService}, "https": {model.EdgeHTTP, model.KindService},
	"ws": {model.EdgeHTTP, model.KindService}, "wss": {model.EdgeHTTP, model.KindService},
	"grpc": {model.EdgeGRPC, model.KindService}, "grpcs": {model.EdgeGRPC, model.KindService}, "dns": {model.EdgeGRPC, model.KindService},
	"postgres": {model.EdgeDatabase, model.KindDatabase}, "postgresql": {model.EdgeDatabase, model.KindDatabase},
	"mysql": {model.EdgeDatabase, model.KindDatabase}, "mariadb": {model.EdgeDatabase, model.KindDatabase},
	"mongodb": {model.EdgeDatabase, model.KindDatabase}, "mongodb+srv": {model.EdgeDatabase, model.KindDatabase},
	"sqlserver": {model.EdgeDatabase, model.KindDatabase}, "cassandra": {model.EdgeDatabase, model.KindDatabase},
	"redis": {model.EdgeCache, model.KindCache}, "rediss": {model.EdgeCache, model.KindCache}, "memcached": {model.EdgeCache, model.KindCache},
	"amqp": {model.EdgeBroker, model.KindBroker}, "amqps": {model.EdgeBroker, model.KindBroker},
	"kafka": {model.EdgeBroker, model.KindBroker}, "nats": {model.EdgeBroker, model.KindBroker}, "tls": {model.EdgeNetwork, model.KindService},
}

// netSchemes are other network schemes that name a host even without a port.
var netSchemes = map[string]bool{"tcp": true, "udp": true, "thrift": true, "zk": true, "zookeeper": true, "consul": true, "etcd": true,
	"ldap": true, "ldaps": true, "smtp": true, "smtps": true, "ftp": true, "sftp": true, "mqtt": true, "mqtts": true, "stomp": true,
	"nats": true, "ssh": true, "s3": true, "lb": true, "lb-ws": true, "consul+http": true}

var portKinds = map[int][2]string{
	5432: {model.EdgeDatabase, model.KindDatabase}, 3306: {model.EdgeDatabase, model.KindDatabase},
	27017: {model.EdgeDatabase, model.KindDatabase}, 1433: {model.EdgeDatabase, model.KindDatabase}, 9042: {model.EdgeDatabase, model.KindDatabase},
	6379: {model.EdgeCache, model.KindCache}, 11211: {model.EdgeCache, model.KindCache},
	9092: {model.EdgeBroker, model.KindBroker}, 5672: {model.EdgeBroker, model.KindBroker}, 4222: {model.EdgeBroker, model.KindBroker},
	50051: {model.EdgeGRPC, model.KindService},
}

var (
	topicKey = regexp.MustCompile(`(?i)(topic|queue|channel|subject|stream|exchange)`)
	pubKey   = regexp.MustCompile(`(?i)(^|[-_.])(pub|publish|publisher|produce|producer|out|outbound|output|send|sender|emit|write|dest|destination|sink)([-_.]|$)`)
	subKey   = regexp.MustCompile(`(?i)(^|[-_.])(sub|subscribe|subscriber|subscription|consume|consumer|in|inbound|input|listen|listener|read|receive|source)([-_.]|$)`)
	// Underscores are not valid DNS, but compose service names use them
	// (plugin_daemon, ssrf_proxy) and Docker resolves them.
	hostLike   = regexp.MustCompile(`^[a-zA-Z0-9]([a-zA-Z0-9_-]*[a-zA-Z0-9])?(\.[a-zA-Z0-9]([a-zA-Z0-9_-]*[a-zA-Z0-9])?)*$`)
	topicLike  = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9._\-/:]*$`)
	interpOnly = regexp.MustCompile(`^\$\{[^}]*\}$|^\{\{.*\}\}$|^\$[A-Z_]+$`)
)

// placeholders are values that stand in for "not set" (ENV RABBITMQ_HOST unset).
var placeholders = map[string]bool{"unset": true, "none": true, "null": true, "nil": true, "undefined": true, "changeme": true,
	"change-me": true, "change_me": true, "todo": true, "tbd": true, "placeholder": true, "n/a": true, "na": true, "-": true}

var callbackKey = regexp.MustCompile(`(?i)(call[-_.]?back|redirect|return[-_.]?ur[il]|post[-_.]?logout)`)

// IsLocalHost reports hosts that never point at another service.
func IsLocalHost(h string) bool {
	h = strings.ToLower(h)
	switch h {
	case "", "localhost", "127.0.0.1", "0.0.0.0", "::1", "host.docker.internal", "example.com", "example.org":
		return true
	}
	return strings.HasSuffix(h, ".example.com") || strings.HasSuffix(h, ".local") && !strings.HasSuffix(h, ".cluster.local") || strings.HasSuffix(h, ".localhost")
}

// AnalyzeValue looks at one key/value pair from config and returns the
// dependency targets it names. Values under secret-looking keys are ignored
// and credentials inside URLs are dropped.
func AnalyzeValue(key, value string) []Target {
	if IsSecretKey(key) {
		return nil
	}
	value = expandDefaults(strings.Trim(strings.TrimSpace(value), `"'`))
	// spring.config.import: optional:configserver:http://config-server:8888
	for _, p := range []string{"optional:", "configserver:"} {
		value = strings.TrimPrefix(value, p)
	}
	if value == "" || interpOnly.MatchString(value) || len(value) > 2048 || placeholders[strings.ToLower(value)] {
		return nil
	}
	// OAuth redirect and callback URIs name where a browser or app comes
	// back to, not a service this one calls.
	if callbackKey.MatchString(key) || selfNameKey.MatchString(key) {
		return nil
	}
	lastKey := key
	if i := strings.LastIndexAny(key, ".:"); i >= 0 {
		lastKey = key[i+1:]
	}
	// JSON Schema ids ("$schema": "https://flagd.dev/schema/...") name the
	// file's format, not a service.
	if lastKey == "$schema" || lastKey == "$id" || lastKey == "$ref" {
		return nil
	}
	// Topics and queues by key name, unless the value is clearly an address.
	if isTopicKey(lastKey) && !strings.Contains(value, "://") && !allHostPorts(value) {
		edge := model.EdgeTopic
		switch {
		case pubKey.MatchString(lastKey):
			edge = model.EdgePublish
		case subKey.MatchString(lastKey):
			edge = model.EdgeConsume
		}
		var out []Target
		for _, t := range splitList(value) {
			if topicLike.MatchString(t) && !isNumber(t) && t != "true" && t != "false" {
				out = append(out, Target{Name: t, EdgeKind: edge, ToKind: model.KindTopic, Detail: "topic named by " + key})
			}
		}
		return out
	}
	var out []Target
	for _, part := range splitList(value) {
		if t, ok := analyzeAddress(key, part); ok {
			out = append(out, t)
		}
	}
	return out
}

var (
	hostWords = map[string]bool{"url": true, "urls": true, "uri": true, "uris": true, "host": true, "hosts": true, "hostname": true,
		"addr": true, "addrs": true, "address": true, "addresses": true, "endpoint": true, "endpoints": true, "server": true,
		"servers": true, "service": true, "target": true, "dsn": true, "broker": true, "brokers": true, "upstream": true,
		"conn": true, "connection": true, "connectionstring": true, "baseurl": true, "bootstrap": true}
	bareHostWords = map[string]bool{"host": true, "hostname": true, "addr": true, "address": true, "url": true, "endpoint": true,
		"upstream": true, "target": true}
	keySplit  = regexp.MustCompile(`[^A-Za-z0-9]+`)
	camelEdge = regexp.MustCompile(`([a-z0-9])([A-Z])`)
)

// addressKey reports keys whose last word names an address: ORDERS_ADDR,
// catalogueHost, spring.datasource.url, bootstrap-servers. Words inside
// other words (secURIty, HOSTBUILDER) and earlier words (CARGO_TARGET_..._LINKER)
// do not count.
func addressKey(key string, words map[string]bool) bool {
	toks := keySplit.Split(camelEdge.ReplaceAllString(key, "${1}_${2}"), -1)
	var t []string
	for _, x := range toks {
		if x != "" {
			t = append(t, strings.ToLower(x))
		}
	}
	if len(t) == 0 {
		return false
	}
	last := t[len(t)-1]
	if words[last] {
		return true
	}
	if len(t) >= 2 && words[t[len(t)-2]+last] { // connection_string, base_url
		return true
	}
	// ORDERS_HOST_PORT and DB_URL_RO style suffixes
	if len(t) >= 2 && (last == "port" || last == "ro" || last == "rw" || last == "primary" || last == "default") {
		return words[t[len(t)-2]]
	}
	return false
}

// placeholderDefault matches ${VAR:default} (Spring), ${VAR:-default} and
// ${VAR-default} (shell, compose); the default is what runs when the
// variable is unset.
var placeholderDefault = regexp.MustCompile(`\$\{[A-Za-z_][A-Za-z0-9_.]*(?::-|:|-)([^{}]*)\}`)

// otelEnvRef matches the "${env:" provider prefix of collector configs.
var otelEnvRef = regexp.MustCompile(`\$\{env:`)

// expandDefaults replaces ${VAR:-default} and ${VAR-default} by the default,
// innermost first (${A:-${B:-http://api:5001}}).
func expandDefaults(v string) string {
	// The OpenTelemetry collector writes ${env:NAME} and ${env:NAME:-default};
	// "env:" is a provider prefix, not a variable with a default.
	v = otelEnvRef.ReplaceAllString(v, "${")
	for i := 0; i < 4 && strings.Contains(v, "${"); i++ {
		n := placeholderDefault.ReplaceAllString(v, "$1")
		if n == v {
			break
		}
		v = n
	}
	return v
}

// ExpandDefaults is expandDefaults for readers.
func ExpandDefaults(v string) string { return expandDefaults(v) }

// IsAddressKey reports a config key whose last part says its value is an
// address (host, address, url, endpoint, upstream, target).
func IsAddressKey(key string) bool {
	if i := strings.LastIndexAny(key, ".:"); i >= 0 {
		key = key[i+1:]
	}
	return addressKey(key, bareHostWords) || addressKey(key, hostWords)
}

// selfNameKey matches keys that give a node its own name in a cluster
// (WEAVIATE_CLUSTER_HOSTNAME=node1, NODE_NAME), not a peer's address.
var selfNameKey = regexp.MustCompile(`(?i)cluster[_.-]?hostname$|(^|[_.-])node[_.-]?name$|advertised?[_.-]?(host|addr|address|listeners?)$`)

// placeholderHost reports a host written as an example to be replaced
// (your-endpoint, xxx.eu-central-1.xxx.aws.tidbcloud.com).
func placeholderHost(h string) bool {
	h = strings.ToLower(h)
	return strings.HasPrefix(h, "your-") || strings.HasPrefix(h, "replace-") || strings.HasSuffix(h, "-ip-address") || strings.HasSuffix(h, "_ip_address") || strings.HasPrefix(h, "your_") || strings.HasPrefix(h, "my-") && strings.Contains(h, ".") ||
		strings.Contains(h, "xxx") || h == "host" || h == "hostname" || h == "true" || h == "false" || h == "none" || h == "null"
}

// isTopicKey reports keys that name a topic or queue. "upstream" holds
// "stream" but names an address.
func isTopicKey(k string) bool {
	return topicKey.MatchString(strings.ReplaceAll(strings.ToLower(k), "upstream", ""))
}

// allHostPorts reports values made only of host:port pairs, which are
// addresses even under a key such as EVENTS_QUEUE_ADDR.
func allHostPorts(v string) bool {
	parts := splitList(v)
	for _, p := range parts {
		if _, port, err := net.SplitHostPort(p); err != nil || !isNumber(port) {
			return false
		}
	}
	return len(parts) > 0
}

// localScheme matches values like forward:/fallback, classpath:/x, file:/x:
// a scheme with one slash never names another host.
var localScheme = regexp.MustCompile(`^[a-zA-Z][a-zA-Z0-9+.-]*:/([^/]|$)`)

// bucketSchemes are URL schemes whose host part is a bucket or container
// name in an object store, not a network host.
var bucketSchemes = map[string]bool{"s3": true, "s3a": true, "gs": true, "gcs": true, "az": true, "abfs": true, "abfss": true, "wasb": true, "wasbs": true, "oss": true}

func analyzeAddress(key, v string) (Target, bool) {
	if localScheme.MatchString(v) {
		return Target{}, false
	}
	if strings.HasPrefix(v, "jdbc:") {
		v = strings.TrimPrefix(v, "jdbc:")
	}
	if strings.Contains(v, "://") {
		u, err := url.Parse(v)
		if err != nil {
			return Target{}, false
		}
		// s3://profiles?endpoint=http://seaweedfs:8333 names a bucket; the
		// store it lives in is the endpoint, when one is given.
		if bucketSchemes[strings.ToLower(u.Scheme)] {
			for _, k := range []string{"endpoint", "endpoint_url", "s3_endpoint"} {
				if ep := u.Query().Get(k); strings.Contains(ep, "://") {
					return analyzeAddress(key, ep)
				}
			}
			return Target{}, false
		}
		host := u.Hostname()
		if u.Scheme == "dns" { // grpc dns:///orders:50051
			host = strings.TrimPrefix(u.Path, "/")
			if h, _, err := net.SplitHostPort(host); err == nil {
				host = h
			}
		}
		if IsLocalHost(host) || strings.ContainsAny(host, "${}") || !hostLike.MatchString(host) || isIP(host) || placeholderHost(host) {
			return Target{}, false
		}
		kinds, ok := schemeKinds[strings.ToLower(u.Scheme)]
		if !ok {
			// An unknown scheme with no port is usually an app link
			// (maui://authcallback, myapp://login), not a network address.
			if u.Port() == "" && !netSchemes[strings.ToLower(u.Scheme)] {
				return Target{}, false
			}
			kinds = [2]string{model.EdgeNetwork, model.KindService}
		}
		if kinds[0] == model.EdgeHTTP && strings.Contains(strings.ToLower(key), "grpc") {
			kinds = [2]string{model.EdgeGRPC, model.KindService}
		}
		return Target{Name: strings.ToLower(host), EdgeKind: kinds[0], ToKind: kinds[1], Detail: u.Scheme + " address in " + key}, true
	}
	// host:port or bare host, only when the key's last part says it is an
	// address (Logging.Hosting.Lifetime is not; Orders.Host is).
	lastKey := key
	if i := strings.LastIndexAny(key, ".:"); i >= 0 {
		lastKey = key[i+1:]
	}
	if !addressKey(lastKey, hostWords) {
		return Target{}, false
	}
	host, portStr := v, ""
	if h, p, err := net.SplitHostPort(v); err == nil {
		host, portStr = h, p
	}
	if IsLocalHost(host) || !hostLike.MatchString(host) || isNumber(host) || isIP(host) || placeholderHost(host) {
		return Target{}, false
	}
	// A bare word under a key like SERVICE_NAME is usually the own name, not a target.
	if portStr == "" && !strings.Contains(host, ".") && !addressKey(lastKey, bareHostWords) {
		return Target{}, false
	}
	kinds := [2]string{model.EdgeNetwork, model.KindService}
	knownPort := false
	if port, err := strconv.Atoi(portStr); err == nil {
		if k, ok := portKinds[port]; ok {
			kinds, knownPort = k, true
		}
	}
	lk := strings.ToLower(key)
	switch {
	case knownPort: // a well-known port (6379, 5432, 9092) says more than the key name
	case strings.Contains(lk, "grpc"):
		kinds = [2]string{model.EdgeGRPC, model.KindService}
	case strings.Contains(lk, "redis") || strings.Contains(lk, "cache"):
		kinds = [2]string{model.EdgeCache, model.KindCache}
	case strings.Contains(lk, "kafka") || strings.Contains(lk, "rabbit") || strings.Contains(lk, "nats") || strings.Contains(lk, "broker"):
		kinds = [2]string{model.EdgeBroker, model.KindBroker}
	case strings.Contains(lk, "db") || strings.Contains(lk, "database") || strings.Contains(lk, "postgres") || strings.Contains(lk, "mysql") || strings.Contains(lk, "mongo"):
		kinds = [2]string{model.EdgeDatabase, model.KindDatabase}
	}
	return Target{Name: strings.ToLower(host), EdgeKind: kinds[0], ToKind: kinds[1], Detail: "address in " + key}, true
}

// HostCandidates returns names to try, most specific first, for a host such as
// orders.shop.svc.cluster.local -> [orders.shop.svc.cluster.local orders.shop orders].
func HostCandidates(host string) []string {
	host = strings.ToLower(strings.TrimSuffix(host, "."))
	out := []string{host}
	labels := strings.Split(host, ".")
	if len(labels) == 1 {
		return out
	}
	for _, suf := range []string{".svc.cluster.local", ".svc"} {
		if strings.HasSuffix(host, suf) {
			base := strings.TrimSuffix(host, suf)
			bl := strings.Split(base, ".")
			out = append(out, base, bl[0])
			// StatefulSet pod DNS: nacos-0.nacos-headless.ns.svc.cluster.local
			// names pod nacos-0 of headless service nacos-headless.
			if len(bl) >= 3 {
				svc := bl[1]
				out = append(out, svc, strings.TrimSuffix(svc, "-headless"), podOrdinal.ReplaceAllString(bl[0], ""))
			}
			return dedupe(out)
		}
	}
	// name.namespace, a common in-cluster short form.
	if len(labels) == 2 && !looksLikePublicTLD(labels[1]) {
		out = append(out, labels[0])
	}
	return dedupe(out)
}

var podOrdinal = regexp.MustCompile(`-\d+$`)

func looksLikePublicTLD(s string) bool {
	switch s {
	case "com", "net", "org", "io", "dev", "ai", "co", "app", "cloud", "in", "uk", "de", "us", "eu",
		"invalid", "example", "edu", "gov", "info", "me", "sh", "tech", "xyz":
		return true
	}
	return false
}

func splitList(v string) []string {
	var out []string
	for _, p := range strings.FieldsFunc(v, func(r rune) bool { return r == ',' || r == ';' || r == ' ' }) {
		if p = strings.TrimSpace(p); p != "" {
			out = append(out, p)
		}
	}
	return out
}

func isNumber(s string) bool { _, err := strconv.ParseFloat(s, 64); return err == nil }
func isIP(s string) bool     { return net.ParseIP(s) != nil }

func dedupe(in []string) []string {
	seen := map[string]bool{}
	var out []string
	for _, s := range in {
		if !seen[s] {
			seen[s] = true
			out = append(out, s)
		}
	}
	return out
}
