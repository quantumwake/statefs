package main

// The questions of the guided setup, in the order of the deploy guide's
// decisions: cloud and region, domain, images, database, sign-in,
// certificates, sizes. Each question is one answer key. The key of a
// Terraform input is its variable name, or the path of an object
// attribute ("oidc.issuer", "existing_database.dsn_secret.name"). A
// setup decision that is not a Terraform input ("sign_in") has Setup set.
//
// variables_test.go reads both roots' variables.tf and fails when a
// variable or object attribute has no question here (or no secret in
// secrets.go), when a question names an input that variables.tf does
// not have, or when a default here differs from the default there.

import (
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strings"
)

// kind is the type of an answer.
type kind int

const (
	kString kind = iota
	kInt
	kBool
	kList // a list of strings
)

// section groups the questions under one heading in the prompts.
type section int

const (
	secCloud section = iota
	secDomain
	secImages
	secDatabase
	secSignIn
	secCertificates
	secSizes
	secAdvanced
)

var sectionTitles = [...]string{
	"Cloud and region",
	"Domain and instance label",
	"Images",
	"Database",
	"Sign-in",
	"Certificates",
	"Sizes",
	"Advanced (defaults from variables.tf)",
}

// question is one answer of the setup.
type question struct {
	Key     string
	Setup   bool     // a setup decision, not a Terraform input
	Clouds  []string // nil: every cloud
	Section section
	Kind    kind
	Enum    []string // the allowed values of a string
	Prompt  string
	Help    string // one line under the prompt
	// Advanced questions are asked only with --advanced. Otherwise
	// they take their default, or the value a flag or values file gives.
	Advanced bool
	// Required: an answer is necessary. Default is then not used (it
	// only records variables.tf's default for the drift test); DefaultFn
	// may still offer a value from earlier answers.
	Required bool
	// Nullable: an empty answer is null, and Terraform uses its own
	// default (for example instance: three random words).
	Nullable bool
	// Default is variables.tf's default (nil: null). DefaultFn, when
	// set, gives a better default from earlier answers.
	Default   any
	DefaultFn func(c *ctx) any
	// When reports whether the question applies. nil: always.
	When func(c *ctx) bool
	// Check validates an answer the way variables.tf does.
	Check func(v any, c *ctx) error
}

func (q *question) forCloud(cloud string) bool {
	return q.Clouds == nil || slices.Contains(q.Clouds, cloud)
}

func (q *question) applies(c *ctx) bool {
	if !q.forCloud(c.cloud()) {
		return false
	}
	return q.When == nil || q.When(c)
}

func (q *question) defaultValue(c *ctx) any {
	if q.DefaultFn != nil {
		return q.DefaultFn(c)
	}
	return q.Default
}

// defaultImageRegistry is where .github/workflows/images.yml pushes the
// statefs images.
const defaultImageRegistry = "ghcr.io/quantumwake"

// ctx is what a question sees: the folder name and the answers so far.
type ctx struct {
	name     string
	imageTag string // the checkout's image tag: its release tag, else its short commit
	ans      answers
	layers   []layer // the flags, the values file, the stored answers
}

// given reports whether a flag, the values file or the stored answers
// give a key under prefix. A decision then defaults to the choice those
// keys need: oidc.issuer without sign_in means sign_in = oidc.
func (c *ctx) given(prefixes ...string) bool {
	for _, l := range c.layers {
		for k := range l.vals {
			for _, p := range prefixes {
				if k == p || strings.HasPrefix(k, p+".") {
					return true
				}
			}
		}
	}
	return false
}

func (c *ctx) str(k string) string { s, _ := c.ans[k].(string); return s }
func (c *ctx) num(k string) int    { n, _ := c.ans[k].(int); return n }
func (c *ctx) flag(k string) bool  { b, _ := c.ans[k].(bool); return b }
func (c *ctx) cloud() string       { return c.str("cloud") }
func (c *ctx) is(k, v string) bool { return c.str(k) == v }

var (
	do  = []string{cloudDigitalOcean}
	aws = []string{cloudAWS}
)

// The validation rules of variables.tf, word for word where they exist.
var (
	domainRE  = regexp.MustCompile(`^([a-z0-9]([a-z0-9-]*[a-z0-9])?\.)+[a-z]{2,}$`)
	tagRE     = regexp.MustCompile(`^[A-Za-z0-9_][A-Za-z0-9_.-]{0,127}$`)
	sslmodes  = []string{"disable", "allow", "prefer", "require", "verify-ca", "verify-full"}
	signups   = []string{"open", "invite", "closed"}
	errNeeded = errors.New("an answer is necessary")
)

func checkDomain(v any, _ *ctx) error {
	if !domainRE.MatchString(v.(string)) {
		return errors.New("parent_domain is a lowercase domain name, for example inst.example.com")
	}
	return nil
}

func checkInstance(v any, _ *ctx) error {
	if v == nil {
		return nil
	}
	if !nameRE.MatchString(v.(string)) {
		return errors.New("instance is 1-24 lowercase letters, digits or dashes, not starting or ending with a dash")
	}
	return nil
}

func checkRegistry(v any, _ *ctx) error {
	s := v.(string)
	if strings.Contains(s, "://") || strings.HasSuffix(s, "/") || strings.ContainsAny(s, " \t@") {
		return errors.New("image_registry is a registry path with no scheme and no trailing slash, for example registry.digitalocean.com/acme")
	}
	return nil
}

func checkTag(v any, _ *ctx) error {
	if !tagRE.MatchString(v.(string)) {
		return errors.New("image_tag is an image tag: letters, digits, '_', '.' or '-', at most 128")
	}
	return nil
}

func checkEmail(v any, _ *ctx) error {
	s := v.(string)
	if i := strings.Index(s, "@"); i < 1 || i == len(s)-1 || strings.ContainsAny(s, " \t") {
		return errors.New("letsencrypt_email is an email address")
	}
	return nil
}

func checkIssuer(v any, _ *ctx) error {
	if !strings.HasPrefix(v.(string), "https://") {
		return errors.New("oidc.issuer starts with https://")
	}
	return nil
}

func checkScope(v any, _ *ctx) error {
	if !slices.Contains(strings.Split(v.(string), " "), "openid") {
		return errors.New("oidc.cli_scope and oidc.console_scope must include openid")
	}
	return nil
}

func checkNodeCount(v any, c *ctx) error {
	if m := c.num("members"); v.(int) < m {
		return fmt.Errorf("node_count must be at least members (%d): two members of a group never share a node", m)
	}
	return nil
}

func checkRange(lo, hi int, msg string) func(any, *ctx) error {
	return func(v any, _ *ctx) error {
		if n := v.(int); n < lo || n > hi {
			return errors.New(msg)
		}
		return nil
	}
}

func atLeast(lo int, key string) func(any, *ctx) error {
	return checkRange(lo, 1<<30, fmt.Sprintf("%s is at least %d", key, lo))
}

func notEmptyList(key string) func(any, *ctx) error {
	return func(v any, _ *ctx) error {
		for _, s := range v.([]string) {
			if strings.TrimSpace(s) == "" {
				return fmt.Errorf("%s has an empty entry", key)
			}
		}
		return nil
	}
}

// registryHost is the host part of a registry path.
func registryHost(reg string) string {
	h, _, _ := strings.Cut(reg, "/")
	return h
}

func pullSecret(c *ctx) bool { return c.flag("image_pull_secret") }
func existingDB(c *ctx) bool { return c.is("database_source", "existing") }
func managedDB(c *ctx) bool  { return !existingDB(c) }
func dbPassword(c *ctx) bool { return existingDB(c) && c.is("existing_database_login", "password") }
func dbSecret(c *ctx) bool   { return existingDB(c) && c.is("existing_database_login", "secret") }
func withOIDC(c *ctx) bool   { return c.is("sign_in", "oidc") }

// questions, in the order they are asked.
var questions = []*question{
	// ---- cloud and region
	{Key: "cloud", Setup: true, Section: secCloud, Kind: kString, Enum: clouds, Required: true,
		Prompt: "Cloud", Help: "The Terraform root under deploy/terraform."},
	{Key: "region", Clouds: do, Section: secCloud, Kind: kString, Default: "nyc3",
		Prompt: "Region", Help: "A DigitalOcean region with Spaces: nyc3, sfo3, ams3, fra1, sgp1, syd1."},
	{Key: "region", Clouds: aws, Section: secCloud, Kind: kString, Default: "us-east-1",
		Prompt: "Region", Help: "The AWS region for everything."},
	{Key: "aws_profile", Clouds: aws, Section: secCloud, Kind: kString, Nullable: true,
		Prompt: "AWS profile", Help: "Empty: the environment's credentials (AWS_PROFILE, keys, SSO)."},

	// ---- domain
	{Key: "parent_domain", Section: secDomain, Kind: kString, Required: true, Check: checkDomain,
		Prompt: "Parent domain", Help: "A domain you already delegated to the cloud's DNS, for example inst.example.com."},
	{Key: "instance", Section: secDomain, Kind: kString, Nullable: true, Check: checkInstance,
		DefaultFn: func(c *ctx) any { return c.name },
		Prompt:    "Instance label", Help: "The first part of every host name. Enter - for three random words."},

	// ---- images
	{Key: "image_registry", Section: secImages, Kind: kString, Required: true, Check: checkRegistry,
		DefaultFn: func(c *ctx) any { return defaultImageRegistry },
		Prompt:    "Image registry", Help: "The registry path of the statefs images, for example registry.digitalocean.com/acme."},
	{Key: "image_tag", Section: secImages, Kind: kString, Required: true, Check: checkTag,
		DefaultFn: func(c *ctx) any { return c.imageTag },
		Prompt:    "Image tag",
		Help:      "The default is this checkout's tag: its release tag, else its short commit. make -f deploy/clusters.mk images pushes the same tag."},
	{Key: "registry_integration", Clouds: do, Section: secImages, Kind: kBool, Default: false,
		DefaultFn: func(c *ctx) any { return registryHost(c.str("image_registry")) == "registry.digitalocean.com" },
		Prompt:    "Pull from this account's DigitalOcean Container Registry with no pull secret?"},
	{Key: "image_pull_secret", Setup: true, Section: secImages, Kind: kBool, Default: false,
		DefaultFn: func(c *ctx) any { return c.given("image_pull_server", "image_pull_username") },
		Prompt:    "Does the registry need a user name and a password (a pull secret)?",
		Help:      "No for public images, ECR in the same AWS account, or the DigitalOcean registry integration."},
	{Key: "image_pull_server", Section: secImages, Kind: kString, Default: "", Required: true, When: pullSecret,
		DefaultFn: func(c *ctx) any { return pullServer(c.str("image_registry")) },
		Prompt:    "Registry host for the pull secret"},
	{Key: "image_pull_username", Section: secImages, Kind: kString, Default: "", Required: true, When: pullSecret,
		Prompt: "Registry user name"},

	// ---- database
	{Key: "database_source", Clouds: do, Section: secDatabase, Kind: kString, Enum: []string{"managed", "existing"}, Default: "managed",
		DefaultFn: func(c *ctx) any {
			if c.given("existing_database", "existing_database_login") {
				return "existing"
			}
			return "managed"
		},
		Prompt: "Database", Help: "managed: Terraform makes a new managed PostgreSQL. existing: a PostgreSQL that you have."},
	{Key: "existing_database_login", Setup: true, Clouds: do, Section: secDatabase, Kind: kString, Enum: []string{"password", "secret"}, Default: "password",
		DefaultFn: func(c *ctx) any {
			if c.given("existing_database.dsn_secret") {
				return "secret"
			}
			return "password"
		},
		When:   existingDB,
		Prompt: "How does the directory log in?",
		Help:   "password: host, user, and the password from your shell (never in state). secret: a Kubernetes Secret holds the whole connection string."},
	{Key: "existing_database.host", Clouds: do, Section: secDatabase, Kind: kString, Default: "", Required: true, When: dbPassword,
		Prompt: "Database host"},
	{Key: "existing_database.port", Clouds: do, Section: secDatabase, Kind: kInt, Default: 5432, When: dbPassword,
		Check: checkRange(1, 65535, "existing_database.port is 1-65535"), Prompt: "Database port"},
	{Key: "existing_database.name", Clouds: do, Section: secDatabase, Kind: kString, Default: "statefs", When: dbPassword,
		Prompt: "Database name"},
	{Key: "existing_database.user", Clouds: do, Section: secDatabase, Kind: kString, Default: "", Required: true, When: dbPassword,
		Prompt: "Database user"},
	{Key: "existing_database.sslmode", Clouds: do, Section: secDatabase, Kind: kString, Enum: sslmodes, Default: "require", When: dbPassword,
		Prompt: "Database sslmode"},
	{Key: "existing_database.dsn_secret.name", Clouds: do, Section: secDatabase, Kind: kString, Required: true, When: dbSecret,
		Prompt: "Secret name (in the statefs namespace)"},
	{Key: "existing_database.dsn_secret.key", Clouds: do, Section: secDatabase, Kind: kString, Default: "externalDSN", When: dbSecret,
		Prompt: "Key in the Secret that holds the connection string"},

	// ---- sign-in
	{Key: "sign_in", Setup: true, Section: secSignIn, Kind: kString, Enum: []string{"none", "oidc"}, Default: "none",
		DefaultFn: func(c *ctx) any {
			if c.given("oidc") {
				return "oidc"
			}
			return "none"
		},
		Prompt: "Sign-in", Help: "none: passwords and key pairs only (add a provider later). oidc: your OpenID Connect provider."},
	{Key: "oidc.issuer", Section: secSignIn, Kind: kString, Required: true, When: withOIDC, Check: checkIssuer,
		Prompt: "Issuer URL"},
	{Key: "oidc.client_id", Section: secSignIn, Kind: kString, Required: true, When: withOIDC,
		Prompt: "Client id", Help: "A public client (PKCE): the id is not a secret."},
	{Key: "oidc.signup", Section: secSignIn, Kind: kString, Enum: signups, Default: "invite", When: withOIDC,
		Prompt: "Sign-up"},
	{Key: "oidc.cli_scope", Section: secSignIn, Kind: kString, Default: "openid profile email offline_access", When: withOIDC, Check: checkScope,
		Prompt: "Scope of the CLIs", Help: "Keep offline_access: the CLIs then get a refresh token."},
	{Key: "oidc.console_scope", Section: secSignIn, Kind: kString, Default: "openid profile email", When: withOIDC, Check: checkScope,
		Prompt: "Scope of the home portal"},
	{Key: "oidc.label", Section: secSignIn, Kind: kString, Default: "", When: withOIDC, Advanced: true,
		Prompt: "Label of the sign-in button"},
	{Key: "oidc.audiences", Section: secSignIn, Kind: kList, Default: []string{}, When: withOIDC, Advanced: true,
		Check: notEmptyList("oidc.audiences"), Prompt: "More audiences (comma-separated)"},

	// ---- certificates
	{Key: "letsencrypt_email", Section: secCertificates, Kind: kString, Required: true, Check: checkEmail,
		Prompt: "Email for Let's Encrypt notices"},
	{Key: "letsencrypt_staging", Section: secCertificates, Kind: kBool, Default: false,
		Prompt: "Use the Let's Encrypt staging server?", Help: "For trial runs: no rate limits, but browsers do not trust the certificates."},

	// ---- sizes
	{Key: "members", Section: secSizes, Kind: kInt, Default: 3, Check: atLeast(1, "members"),
		Prompt: "Members in the replication group"},
	{Key: "node_size", Clouds: do, Section: secSizes, Kind: kString, Default: "s-2vcpu-4gb",
		Prompt: "Droplet size of each node"},
	{Key: "node_instance_type", Clouds: aws, Section: secSizes, Kind: kString, Default: "t3.large",
		Prompt: "EC2 instance type of each node"},
	{Key: "node_count", Section: secSizes, Kind: kInt, Default: 3, Check: checkNodeCount,
		DefaultFn: func(c *ctx) any { return max(3, c.num("members")) },
		Prompt:    "Number of nodes", Help: "At least members: two members of a group never share a node."},
	{Key: "db_size", Clouds: do, Section: secSizes, Kind: kString, Default: "db-s-1vcpu-1gb", When: managedDB,
		Prompt: "Managed PostgreSQL size"},
	{Key: "db_instance_class", Clouds: aws, Section: secSizes, Kind: kString, Default: "db.t4g.micro",
		Prompt: "RDS instance class"},

	// ---- advanced: the defaults of variables.tf, asked with --advanced
	{Key: "vpc_ip_range", Clouds: do, Section: secAdvanced, Kind: kString, Nullable: true, Advanced: true,
		Prompt: "Private IP range of the new VPC (empty: DigitalOcean picks one)"},
	{Key: "availability_zones", Clouds: aws, Section: secAdvanced, Kind: kInt, Default: 2, Advanced: true,
		Check: checkRange(2, 3, "availability_zones is 2 or 3"), Prompt: "Availability zones (2 or 3)"},
	{Key: "vpc_cidr", Clouds: aws, Section: secAdvanced, Kind: kString, Default: "10.40.0.0/16", Advanced: true,
		Prompt: "CIDR of the new VPC"},
	{Key: "kubernetes_version_prefix", Clouds: do, Section: secAdvanced, Kind: kString, Default: "", Advanced: true,
		Prompt: "Kubernetes version prefix, for example 1.34. (empty: the newest)"},
	{Key: "kubernetes_version", Clouds: aws, Section: secAdvanced, Kind: kString, Nullable: true, Advanced: true,
		Prompt: "EKS Kubernetes version (empty: the EKS default)"},
	{Key: "ha_control_plane", Clouds: do, Section: secAdvanced, Kind: kBool, Default: false, Advanced: true,
		Prompt: "High-availability control plane (billed separately)?"},
	{Key: "control_plane_allowed_cidrs", Clouds: do, Section: secAdvanced, Kind: kList, Default: []string{}, Advanced: true,
		Check: notEmptyList("control_plane_allowed_cidrs"), Prompt: "CIDRs that reach the Kubernetes API (comma-separated; empty: all)"},
	{Key: "api_allowed_cidrs", Clouds: aws, Section: secAdvanced, Kind: kList, Default: []string{"0.0.0.0/0"}, Advanced: true,
		Check: notEmptyList("api_allowed_cidrs"), Prompt: "CIDRs that reach the Kubernetes API (comma-separated)"},
	{Key: "admin_principal_arns", Clouds: aws, Section: secAdvanced, Kind: kList, Default: []string{}, Advanced: true,
		Check: notEmptyList("admin_principal_arns"), Prompt: "More IAM ARNs that get cluster-admin (comma-separated)"},
	{Key: "db_node_count", Clouds: do, Section: secAdvanced, Kind: kInt, Default: 1, Advanced: true, When: managedDB,
		Check: checkRange(1, 3, "db_node_count is 1, 2 or 3"), Prompt: "PostgreSQL nodes (1: no standby)"},
	{Key: "db_allocated_storage_gib", Clouds: aws, Section: secAdvanced, Kind: kInt, Default: 20, Advanced: true,
		Check: atLeast(20, "db_allocated_storage_gib"), Prompt: "Database storage in GiB"},
	{Key: "db_multi_az", Clouds: aws, Section: secAdvanced, Kind: kBool, Default: false, Advanced: true,
		Prompt: "Keep a database standby in a second zone?"},
	{Key: "postgres_version", Clouds: do, Section: secAdvanced, Kind: kString, Default: "16", Advanced: true, When: managedDB,
		Prompt: "PostgreSQL major version"},
	{Key: "postgres_version", Clouds: aws, Section: secAdvanced, Kind: kString, Default: "16", Advanced: true,
		Prompt: "PostgreSQL major version"},
	{Key: "db_max_open_conns", Clouds: do, Section: secAdvanced, Kind: kInt, Default: 6, Advanced: true,
		Check: atLeast(1, "db_max_open_conns"), Prompt: "Directory connection pool per pod"},
	{Key: "db_max_open_conns", Clouds: aws, Section: secAdvanced, Kind: kInt, Default: 10, Advanced: true,
		Check: atLeast(1, "db_max_open_conns"), Prompt: "Directory connection pool per pod"},
	{Key: "database_password_revision", Clouds: do, Section: secAdvanced, Kind: kInt, Default: 1, Advanced: true, When: dbPassword,
		Check: atLeast(1, "database_password_revision"), Prompt: "Database password revision (raise by one to write a new password)"},
	{Key: "dns01_token_revision", Clouds: do, Section: secAdvanced, Kind: kInt, Default: 1, Advanced: true,
		Check: atLeast(1, "dns01_token_revision"), Prompt: "DNS-01 token revision (raise by one to write a new token)"},
	{Key: "member_storage", Section: secAdvanced, Kind: kString, Default: "20Gi", Advanced: true,
		Prompt: "Volume size per member"},
	{Key: "live_tail_streams", Section: secAdvanced, Kind: kInt, Default: 256, Advanced: true,
		Check: atLeast(0, "live_tail_streams"), Prompt: "Live tails that one member serves at once (0: off, and clients poll)"},
	{Key: "query_cache_size", Section: secAdvanced, Kind: kString, Default: "8Gi", Advanced: true,
		Check: checkCacheSize, Prompt: "Size limit of the query cache, for example 8Gi or 512Mi (empty: no cache)"},
	{Key: "statefs_chart", Section: secAdvanced, Kind: kString, Nullable: true, Advanced: true,
		Prompt: "Another statefs chart (empty: deploy/charts/statefs)"},
	{Key: "extra_values", Section: secAdvanced, Kind: kList, Default: []string{}, Advanced: true,
		Prompt: "More values for the statefs chart (set them in the values file)"},
}

// cacheSize is the same pattern as the validation in variables.tf.
var cacheSize = regexp.MustCompile(`^([1-9][0-9]*(Mi|Gi))?$`)

func checkCacheSize(v any, _ *ctx) error {
	s, ok := v.(string)
	if !ok || !cacheSize.MatchString(s) {
		return errors.New("query_cache_size is a size such as 8Gi or 512Mi, or empty")
	}

	return nil
}

// questionFor returns the questions of a key (one per cloud at most).
func questionFor(key, cloud string) *question {
	for _, q := range questions {
		if q.Key == key && q.forCloud(cloud) {
			return q
		}
	}
	return nil
}

// knownKey reports whether key is a question of any cloud.
func knownKey(key string) bool {
	for _, q := range questions {
		if q.Key == key {
			return true
		}
	}
	return false
}

// pullServer is the pull secret's server for a registry path. Docker
// Hub's is https://index.docker.io/v1/: the key kubectl create secret
// docker-registry uses by default, which the kubelet matches for
// docker.io images.
func pullServer(registry string) string {
	h := registryHost(registry)
	if h == "docker.io" || h == "index.docker.io" {
		return "https://index.docker.io/v1/"
	}
	return h
}
