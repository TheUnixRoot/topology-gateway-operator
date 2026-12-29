package guard

import (
	"encoding/base64"
	"encoding/json"
	"math/rand"
	"os"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"testing"
)

// random returns n characters of a set. Tests build their keys at run time: scanners of source code would report a literal one.
func random(r *rand.Rand, set chars, n int) string {
	var all []byte
	for c := range 256 {
		if charsOf[c]&set != 0 {
			all = append(all, byte(c))
		}
	}
	b := make([]byte, n)
	for i := range b {
		b[i] = all[r.Intn(len(all))]
	}
	b[n/2], b[n-1] = '7', 'b' // never only letters, never a dot at the end
	return string(b)
}

func redacted(t testing.TB, s string) string {
	t.Helper()
	r := NewRedactor()
	out := r.Redact(s)
	if back := r.Rehydrate(out); back != s {
		t.Errorf("%q -> %q -> %q", s, out, back)
	}
	return out
}

func TestKeyFormats(t *testing.T) {
	r := rand.New(rand.NewSource(7))
	for _, f := range keyFormats {
		for range 20 {
			key := f.prefix + random(r, f.after&^at, f.min)
			if f.prefix == airtable {
				key = f.prefix + random(r, letters, 14) + "." + random(r, hexDigits, 64)
			}
			for _, around := range [][2]string{{"", ""}, {"use ", " now"}, {`{"k":"`, `"}`}, {"见", "。"}, {"https://", "\n"}} {
				want := around[0] + "[PII:SECRET_KEY_1]" + around[1]
				if got := redacted(t, around[0]+key+around[1]); got != want {
					t.Errorf("%s: %q -> %q", f.prefix, around[0]+key+around[1], got)
				}
			}
			if short := f.prefix + random(r, f.after, f.min)[:f.min/2]; f.min > 20 && len(appendSecrets(nil, "use "+short+" now", false)) > 0 {
				t.Errorf("%s: %q is too short", f.prefix, short)
			}
		}
		if s := f.prefix + strings.Repeat("a", f.min); len(appendSecrets(nil, s, false)) > 0 {
			t.Errorf("%q is not random", s)
		}
	}
}

func TestPrivacyFilterCases(t *testing.T) {
	raw, err := os.ReadFile("testdata/privacy_filter_cases.json")
	if err != nil {
		t.Fatal(err)
	}
	var cases []struct {
		Name, Input string
		Secret      bool
	}
	if err := json.Unmarshal(raw, &cases); err != nil || len(cases) != 20 {
		t.Fatal(len(cases), err)
	}
	for _, c := range cases {
		if got := redacted(t, c.Input); strings.Contains(got, "[PII:SECRET_KEY_1]") != c.Secret {
			t.Errorf("%s: %q -> %q", c.Name, c.Input, got)
		}
	}
}

func TestSecretsInWords(t *testing.T) {
	const x = "[PII:SECRET_KEY_1]"
	long := "aB3xK9pLmN2qR7sT5vW1" + "zYQwErTyUiOp"
	azure := "abc8Q~" + "aB3xK9pLmN2qR7sT5vW1zYQwErTyUiOpA"
	bot := "123456789:A" + "Ab3xK9pLmN2qR7sT5vW1zYQwErTyUiOp_-"
	for in, want := range map[string]string{
		"The password is Hunter2xy.":                                   "The password is " + x + ".",
		"la contraseña es Hunter2xy, gracias":                          "la contraseña es " + x + ", gracias",
		"CONTRASEÑA: Hunter2xy":                                        "CONTRASEÑA: " + x,
		"我的密码是Hunter2xy，谢谢":                                            "我的密码是" + x + "，谢谢",
		"密码：Hunter2xy":                                                 "密码：" + x,
		"**Password:** hunter2":                                        "**Password:** " + x,
		"Password:\nTr0ub4dor&3\n":                                     "Password:\n" + x + "\n",
		"passcode: 483920":                                             "passcode: " + x,
		"DB_PASSWORD=s3cr3t!pw\nPORT=5432":                             "DB_PASSWORD=" + x + "\nPORT=5432",
		`{"password":"p@ss, w0rd","user":"x"}`:                         `{"password":"p@ss, w0rd","user":"x"}`, // a blank: could be a sentence
		`{"password":"p@ss,w0rd","user":"x"}`:                          `{"password":"` + x + `","user":"x"}`,
		`{"dbPassword": "ends-with!"}`:                                 `{"dbPassword": "` + x + `"}`,
		"host=db;password=Abc12345;database=x":                         "host=db;password=" + x + ";database=x",
		"mysql --password Abc12345 -h db":                              "mysql --password " + x + " -h db",
		"password => 'Abc12345',":                                      "password => '" + x + "',",
		`config["api_key"] = "` + long + `"`:                           `config["api_key"] = "` + x + `"`,
		"https://x.com/cb?token=" + long + "&page=2":                   "https://x.com/cb?token=" + x + "&page=2",
		"X-Api-Key: 0f3a9c4b1e7d28a65b90c1f2e3d4a5b6":                  "X-Api-Key: " + x,
		"AccountKey=" + long + "==;EndpointSuffix=core.windows.net":    "AccountKey=" + x + ";EndpointSuffix=core.windows.net",
		"Authorization: Basic YW5hOnNlY3JldA==":                        "Authorization: Basic " + x,
		`-H "Authorization: Bearer ` + long + `"`:                      `-H "Authorization: Bearer ` + x + `"`,
		"bearer " + long:                                               "bearer " + x,
		"curl -u ana:pw99 https://x":                                   "curl -u ana:" + x + " https://x",
		"curl --user='ana:pw99' https://x":                             "curl --user='ana:" + x + "' https://x",
		"azure " + azure + " ok":                                       "azure " + x + " ok",
		"bot" + "/" + bot + "/getMe":                                   "bot/" + x + "/getMe",
		"tf: abcdefghij1234.atlasv1." + long + long:                    "tf: " + x,
		`{\"password\": \"Hunter2xy\"}`:                                `{\"password\": \"` + x + `\"}`,
		`"{\\\"token\\\": \\\"` + long + `\\\"}"`:                      `"{\\\"token\\\": \\\"` + x + `\\\"}"`,
		"token%3D" + long + "%26a%3D1":                                 "token%3D" + x + "%26a%3D1",
		"password: ana@example.com":                                    "password: [PII:EMAIL_1]",
		"password: Abc-612345678":                                      "password: [PII:PHONE_1]", // a phone says who somebody is: V1 wins
		"password: [PII:SECRET_KEY_1]":                                 "password: [PII:SECRET_KEY_1]",
		"db: postgres, password: Abc12345 and token: " + long + " end": "db: postgres, password: " + x + " and token: [PII:SECRET_KEY_2] end",
	} {
		if got := redacted(t, in); got != want {
			t.Errorf("%q\n got %q\nwant %q", in, got, want)
		}
	}
}

// Found by a review of the first version.
func TestSecretsInMoreWords(t *testing.T) {
	const x = "[PII:SECRET_KEY_1]"
	long := "aB3xK9pLmN2qR7sT5vW1" + "zYQwErTyUiOp"
	for in, want := range map[string]string{
		"my password is: Hunter2xy":                                    "my password is: " + x,
		"la contraseña es: Hunter2xy":                                  "la contraseña es: " + x,
		"数据库密码是：Hunter2xy":                                             "数据库密码是：" + x,
		"The API key is: " + long:                                      "The API key is: " + x,
		"The password is\nHunter2xy":                                   "The password is\n" + x,
		"password:\u00a0Hunter2xy":                                     "password:\u00a0" + x,
		"密码：\u3000Hunter2xy":                                           "密码：\u3000" + x,
		`{"password":"Hunter2\"xy99","n":1}`:                           `{"password":"` + x + `","n":1}`,
		`{"password":"ab\"cd1234","n":1}`:                              `{"password":"` + x + `","n":1}`,
		`{"password":"Hunter2xy\\","n":1}`:                             `{"password":"` + x + `\\","n":1}`,
		`"{\"password\":\"Hunter2\\\"xy99\",\"n\":1}"`:                 `"{\"password\":\"` + x + `\",\"n\":1}"`,
		"DB_PASSWORD=pQnTg7!<xYfq%2k\nA=1":                             "DB_PASSWORD=" + x + "\nA=1",
		"DB_PASSWORD=pQnTg7!|xYfq%2k":                                  "DB_PASSWORD=" + x,
		"DB_PASSWORD=pQnTg7!`xYfq%2k":                                  "DB_PASSWORD=" + x,
		"DB_PASSWORD=pQn(Tg7!xYfq%2k":                                  "DB_PASSWORD=" + x,
		`password: "pQn(Tg7!xYfq%2k"`:                                  `password: "` + x + `"`,
		"<li>password: Abc12345</li>":                                  "<li>password: " + x + "</li>",
		"| password: Abc12345 | x |":                                   "| password: " + x + " | x |",
		"curl -u oauth2accesstoken:" + strings.Repeat(long, 20) + " x": "curl -u oauth2accesstoken:" + x + " x",
		"curl --user=ana:pw=99 x":                                      "curl --user=ana:" + x + " x",
		"curl -u glpat-" + long + ":x-oauth-basic x":                   "curl -u " + x + ":[PII:SECRET_KEY_2] x",
		"run `curl -u ana:pw99` first":                                 "run `curl -u ana:" + x + "` first",
		`{"cmd":"curl -u ana:pw99","mail":"none","n":1}`:               `{"cmd":"curl -u ana:` + x + `","mail":"none","n":1}`,
		`{"note":"password: 'Abc12345","user":"x","n":3}`:              `{"note":"password: '` + x + `","user":"x","n":3}`,
		"postgres://ana:Hunter2xy@localhost:5432/db":                   "postgres://ana:" + x + "@localhost:5432/db",
		"redis://:Hunter2xy@redis:6379":                                "redis://:" + x + "@redis:6379",
		"DATABASE_URL=postgres://ana:Hunter2!xy@db.example.com:5432/x": "DATABASE_URL=postgres://ana:[PII:EMAIL_1]:5432/x", // no part of the password is left
		"- name: DB_PASSWORD\n  value: \"Hunter2xy\"":                  "- name: DB_PASSWORD\n  value: \"" + x + "\"",
		`{"name":"DB_PASSWORD","value":"Hunter2xy"}`:                   `{"name":"DB_PASSWORD","value":"` + x + `"}`,
		`<add key="Password" value="Hunter2xy" />`:                     `<add key="Password" value="` + x + `" />`,
		`resource "db" {` + "\n  password               = \"Hunter2xy\"\n  vpc_security_group_ids = 1\n}": `resource "db" {` + "\n  password               = \"" + x + "\"\n  vpc_security_group_ids = 1\n}",
		"password:" + strings.Repeat(" ", 30) + "Hunter2xy":                                               "password:" + strings.Repeat(" ", 30) + x,
		"DB_USER=app\nDB_PASS=Hunter2xy\n":                                                                "DB_USER=app\nDB_PASS=" + x + "\n",
		"auth: { user: 'ana', pass: 'Hunter2xy' }":                                                        "auth: { user: 'ana', pass: '" + x + "' }",
		"smtpPass=Hunter2xy": "smtpPass=" + x, "x --pass Hunter2xy": "x --pass " + x, "PASSWORD1=Hunter2xy": "PASSWORD1=" + x, "DB_PASSWORD_PROD=Hunter2xy": "DB_PASSWORD_PROD=" + x,
		"passwords: Hunter2xy": "passwords: " + x, "SECRET_KEY_BASE=" + long: "SECRET_KEY_BASE=" + x,
		"<user>ana</user><password>Hunter2xy</password>": "<user>ana</user><password>" + x + "</password>",
		"<token>" + long + "</token>":                    "<token>" + x + "</token>", `<string name="password">Hunter2xy</string>`: `<string name="password">` + x + `</string>`,
		"&lt;password&gt;Hunter2xy&lt;/password&gt;": "&lt;password&gt;" + x + "&lt;/password&gt;",
		`["mysql","--password","Hunter2xy"]`:         `["mysql","--password","` + x + `"]`, `["curl", "-u", "ana:Hunter2xy"]`: `["curl", "-u", "ana:` + x + `"]`,
		"La contraseña de la base de datos es Hunter2xy": "La contraseña de la base de datos es " + x,
		"The password for the database is: Hunter2xy":    "The password for the database is: " + x,
		"contraseña del wifi: Hunter2xy":                 "contraseña del wifi: " + x, "Password for ana: Hunter2xy": "Password for ana: " + x,
		`def connect(password: str = "Hunter2xy"):`: `def connect(password: str = "` + x + `"):`,
		"password: string = 'Hunter2xy'":            "password: string = '" + x + "'", `var password string = "Hunter2xy"`: `var password string = "` + x + `"`,
		"password: |\n  Hunter2xy\n":                 "password: |\n  " + x + "\n",
		"DB_PASSWORD=W@$kP8GBaSu&p=XdwQ9rTz\nPORT=1": "DB_PASSWORD=" + x + "\nPORT=1",
		"https://a/b?password=Hunter2xy&user=ana":    "https://a/b?password=" + x + "&user=ana",
		`password := []byte("Hunter2xy")`:            `password := []byte("` + x + `")`, `token := []byte("` + long + `")`: `token := []byte("` + x + `")`, `password = b"Hunter2xy"`: `password = b"` + x + `"`,
		`{"password":"Hunter2xy%5C","n":1}`: `{"password":"` + x + `%5C","n":1}`, `{"password":"Hunter2xy\u005c","n":1}`: `{"password":"` + x + `\u005c","n":1}`,
		"password: password123": "password: " + x,
	} {
		if got := redacted(t, in); got != want {
			t.Errorf("%q\n got %q\nwant %q", in, got, want)
		}
	}
}

// Passwords of generators, in the ways that programs write them. The rest has no digit and no symbol that counts.
func TestGeneratedPasswords(t *testing.T) {
	r := rand.New(rand.NewSource(5))
	const all = "abcdefghijkmnopqrstuvwxyzABCDEFGHJKLMNPQRSTUVWXYZ23456789!@#$%^&*()-_=+[]{};:,.<>?/|~"
	n, missed, tails := 0, 0, 0
	for range 4000 {
		b := make([]byte, 16)
		for i := range b {
			b[i] = all[r.Intn(len(all))]
		}
		p := string(b)
		doc, _ := json.Marshal(map[string]string{"password": p})
		for _, s := range []string{"DB_PASSWORD=" + p + "\nA=1\n", "DB_PASSWORD='" + p + "'\n", `password: "` + p + `"`, string(doc)} {
			n++
			switch got := NewRedactor().Redact(s); {
			case got == s:
				missed++
			case strings.Count(got, "[PII:") != 1 || len(got) > len(s)-len(p)+len("[PII:SECRET_KEY_1]")+1: // ".,;)" at the end can belong to the text
				tails++
			}
		}
	}
	t.Logf("%d: %d missed, %d with a tail", n, missed, tails)
	if missed > n/40 || tails > n/100 {
		t.Errorf("%d of %d passwords missed, %d with a tail", missed, n, tails)
	}
}

// A redaction never breaks a JSON document, whatever its strings hold.
func TestDocumentsStayValid(t *testing.T) {
	seed, n := int64(9), 60000
	if v, err := strconv.Atoi(os.Getenv("SEED")); err == nil {
		seed, n = int64(v), 400000
	}
	words := []string{
		"password", "token", "secret", "Authorization", "curl -u ", "Abc12345", "aB3xK9pLmN2qR7sT", ":", "=", " ", "'", "`", `"`, `\`, "\n", ",", ";", "&", "|", "<", "/", "+", "(", "://", "@", "x",
		"-----BEGIN PRIVATE KEY-----", "-----END PRIVATE KEY-----", strings.Repeat("aB3+", 16), "Bearer ", "是", "密码", "%5C", "%22", `\\`, "\\u005c", "&#92;", "&quot;", "%0A", ",", ">", "<password>", "</password>", "for ", "--password", "user", "value", "name", "[PII:EMAIL_1]", "612345678",
	}
	r := rand.New(rand.NewSource(seed))
	text := func() string {
		var b strings.Builder
		for range r.Intn(8) {
			b.WriteString(words[r.Intn(len(words))])
		}
		return b.String()
	}
	for range n {
		raw, _ := json.Marshal(map[string]any{text(): text(), "password": text(), "z": []any{text(), 1}, "y": 1})
		if r.Intn(2) == 0 {
			raw, _ = json.Marshal(string(raw))
		}
		if got := redacted(t, string(raw)); !json.Valid([]byte(got)) {
			t.Fatalf("%s\n%s", raw, got)
		}
	}
}

func TestNotSecrets(t *testing.T) {
	for _, s := range []string{
		"The password is required and must have 8 characters", "password: string", "password: String!", "password?: string | null",
		"password = os.environ[\"DB_PASSWORD1\"]", "password: ${DB_PASS1}", "password={{ .Values.password1 }}", "password: <your-password-1>",
		"password = getPassword2(user)", "password: $DB_PASS1", "PWD=/home/user/Project2", "password: read-only", "if password != Abc12345 {",
		"token = getUserToken2FromHeader(r)", "secret: my-registry-secret-01", "tokenSecret: &corev1.SecretVolumeSource2{", "max_tokens: 4096",
		"tokens: 1234567890123456", "token_count=1234567890123456", "api_key: YOUR_API_KEY_123456789", "secretName: web-tls-2024-01-01-prod",
		"token: https://auth.example.com/v1/token2", "commit 9f86d081884c7d659a2feaa0c55ad015b1b8a3e6", "eos_token: <|im_end|>",
		"id: 550e8400-e29b-41d4-a716-446655440000", "docker run -u 1000:1000 alpine", "curl -u \"$USER:$PASS\" https://x", "npm_config_cache_directory_for_the_build_1",
		"hf_transformers_model_name_or_path_v2", "Authorization: required", "private_key: rsa.PrivateKey", "-----BEGIN PRIVATE KEY-----",
		"-----BEGIN CERTIFICATE-----\n" + strings.Repeat("MIIB9zCCAX2gAwIBAgIUQ2x", 20) + "\n-----END CERTIFICATE-----",
		`strings.Contains(s, "-----BEGIN PRIVATE KEY-----") && strings.Contains(s, "-----END PRIVATE KEY-----")`,
		"PWD=/Users/alice/code/api-v2", `"PWD": "/Users/alice/dev/app2"`, "PWD=/c/Users/ana/repo2", `pwd=C:\Users\ana1\proj`, "OLDPWD=/srv/k8s+x1",
		`append(os.Environ(), "PGPASSWORD="+password)`, `"grant_type=password&password="+password+"&scope=api"`, `"password="+url.QueryEscape(password)`,
		`"PWD="+cmd.Dir)`, "'password' => 'required|min:8',", "'password' => 'required|string|min:8|confirmed',", `password: "required,min=8"`,
		"deriveKey(password: Uint8Array, salt: Uint8Array)", "secretKey: Uint8Array;", "if (password === confirmPassword2) {", "password = user.password2", "password=db_password1,",
		"password bytes32", "password: bytes32", "Password is SHA-256 hashed", "The password is base64-encoded", "The password is 8-character long", "La contraseña es SHA-256", "密码是SHA-256加密", "密码为base64编码",
		"encryption key: AES-256-GCM-NoPadding", `credentials = "arn:aws:iam::123456789012:role/apiGatewayInvokeRole1"`, "--sasl-password=projects/12345/secrets/my-secret/versions/1",
		"password: vault:secret/data/db1#password", "password: import.meta.env.VITE_PASS1", `{"password": "Password*", "confirmPassword": "Passwords-do-not-match!"}`, `"password": "Contraseña*"`,
		`"password": "***REMOVED***"`, "private_key: ed25519.Ed25519PrivateKey", "oauth2ClientCredentials: Oauth2ClientCredentials", "docker://nginx:1.25@sha256:0a1b", "postgres://user:password@localhost/db",
		"postgres://$USER:$PASS@localhost/db", "http://localhost:8080/@vite/client", `"password": "data:image/png;base64,iVBORw0KGgo1"`,
		"if (!s.includes('-----BEGIN PRIVATE KEY-----')) throw new Error('bad');\n// ============================================================\nconst end = '-----END PRIVATE KEY-----';",
		`{"startsWith":"-----BEGIN PRIVATE KEY-----","sha":"9f86d081884c7d659a2feaa0c55ad015b1b8a3e6","n":1}`,
		`password = password.encode("utf-8")`, `token = base64.b64encode(ciphertext).decode('utf-8')`, "nextToken := p.tokens[p.curr+3].Type", "postgres://[user[:pwd]@][host]", "https://_json_key:{password}@host",
		"password := Hash::make('x1')", `password = f"{prefix}-{uuid4()}"`, `signingKey := []byte("AWS4" + rs)`, "'password' => Hash::make($request->password),",
		"const password = req.body?.password;", "password: user!.password,", `val password = intent?.getStringExtra("password")`, "$password = password_hash($_POST['password'], PASSWORD_DEFAULT);",
		"password: v=>v.length>=8,", `password: isValid?password:"",`, "token: ctx.session?.user?.accessToken2 ?? null,",
		`password: /^(?=.*[A-Z])(?=.*\d).{8,}$/,`, `"password": "^(?=.*[a-z])(?=.*[A-Z]).{8,}$"`, "{ username: '#username', password: '#password' }", "password: 'input[type=password]',",
		`password: "%database_password%"`, `password: "#{ENV['DB_PASSWORD']}"`, "PASSWORD=$$DB_PASSWORD ./run", `<input type="password" asp-for="Password" value="@Model.Password" />`,
		"const RFC9110_TOKEN = /^[!#$%&'*+0-9A-Za-z]+$/", ".input-password:focus{border-color:#1a73e8}", ".token:hover{color:#fff000;padding:2px}", "input[type=password]:focus~label{top:0}",
		`"operationId":"patchAccesscontextmanagerCnrmCloudGoogleComV1beta1NamespacedAccessContextManagerServicePerimeter"`, "INVALID_PASSWORD: 401001,", "--- PASS: TestKeys2 (0.01s)", "PASS: TestKeys2", "# pass 12345678", "passwd: 0x1234", "bypass: v1.22.3a", "first-pass: v1.22.3a",
		"<password>{x1y2z3}</password>", `<label for="password">Passw0rd1</label>`, "a -> b, x => y1234567, Promise<Token>Abcdef12",
		"password: str = Field(min_length=8, max_length=64)", "password = generate_password(length=16)", "password = CharField(write_only=True, min_length=8)",
		"$pass = md5($_POST['pass']);", "$password = mysqli_real_escape_string($con, $_POST['password']);", "RESET_PASSWORD: '/v1/auth/reset-password',",
		"Culture=neutral, PublicKeyToken=b03f5f7f11d50a3a'.", "'password' => 'required|min:8|unique:users',", "'password' => 'required|min:8|same:password_confirmation',",
		"-----BEGIN PRIVATE KEY-----<br", "-----BEGIN PRIVATE KEY-----\n<br", "<pre>\n-----BEGIN PRIVATE KEY-----\nplease paste here\n</pre>\n<br class=\"x\"",
		"密码是必填项", "110105194912310021", "1735372800123456789",
	} {
		if got := redacted(t, s); got != s {
			t.Errorf("%q -> %q", s, got)
		}
	}
}

func TestPrivateKeys(t *testing.T) {
	r := rand.New(rand.NewSource(3))
	line := func() string { return random(r, letters|base64s, 64) }
	block := func(kind string, lines ...string) string {
		return "-----BEGIN " + kind + "-----\n" + strings.Join(lines, "\n") + "\n-----END " + kind + "-----"
	}
	const x = "[PII:SECRET_KEY_1]"
	for _, kind := range []string{"PRIVATE KEY", "RSA PRIVATE KEY", "OPENSSH PRIVATE KEY", "ENCRYPTED PRIVATE KEY", "PGP PRIVATE KEY BLOCK"} {
		key := block(kind, line(), line(), "c2hvcnQ=")
		if got := redacted(t, "key:\n"+key+"\nthanks"); got != "key:\n"+x+"\nthanks" {
			t.Errorf("%s: %q", kind, got)
		}
		quoted, _ := json.Marshal(map[string]string{"k": key + "\nthanks"})
		if got := redacted(t, string(quoted)); got != `{"k":"`+x+`\nthanks"}` {
			t.Errorf("%s in JSON: %q", kind, got)
		}
		b64 := base64.StdEncoding.EncodeToString([]byte(key))
		if kind != "ENCRYPTED PRIVATE KEY" && kind != "PGP PRIVATE KEY BLOCK" {
			if got := redacted(t, "client-key-data: "+b64); got != "client-key-data: "+x {
				t.Errorf("%s in base64: %q", kind, got)
			}
		}
	}
	old := block("RSA PRIVATE KEY", "Proc-Type: 4,ENCRYPTED", "DEK-Info: AES-128-CBC,0123456789ABCDEF", "", line(), "c2hvcnQ=")
	if got := redacted(t, old); got != x {
		t.Errorf("with headers: %q", got)
	}
	cut := "-----BEGIN PRIVATE KEY-----\n" + line() + "\n" + line() + "\n" + line()[:20]
	if got := redacted(t, cut); got != x {
		t.Errorf("cut: %q", got)
	}
	if got := redacted(t, cut+"\nWhat is this file for?"); got != x+"\nWhat is this file for?" {
		t.Errorf("cut, with a question: %q", got)
	}
	for _, sep := range []string{"\t", "→", ": ", " | "} { // as tools show a file to an agent
		var b strings.Builder
		for i, l := range []string{"-----BEGIN PRIVATE KEY-----", line(), line(), line(), line()} {
			b.WriteString("     " + string(rune('1'+i)) + sep + l + "\n")
		}
		if got := redacted(t, b.String()+"done"); got != "     1"+sep+x+"\ndone" {
			t.Errorf("numbered with %q: %q", sep, got)
		}
	}
	source := `k := "-----BEGIN PRIVATE KEY-----\n" +` + "\n\t\"" + line() + `\n" +` + "\n\t\"" + line() + `\n-----END PRIVATE KEY-----"`
	if got := redacted(t, source); got != `k := "`+x+`"` {
		t.Errorf("in source code: %q", got)
	}
	list, _ := json.Marshal([]string{"-----BEGIN PRIVATE KEY-----", line(), line(), "c2hvcnQ=", "-----END PRIVATE KEY-----", "x"})
	if got := redacted(t, string(list)); got != `["`+x+`","x"]` {
		t.Errorf("in a list: %q", got)
	}
	two := block("PRIVATE KEY", line()) + "\nand\n" + block("PRIVATE KEY", line())
	if got := redacted(t, two); got != x+"\nand\n[PII:SECRET_KEY_2]" {
		t.Errorf("two: %q", got)
	}
	cert := "-----BEGIN CERTIFICATE-----\n" + line() + "\n-----END CERTIFICATE-----\n"
	if got := redacted(t, cert+two[:strings.Index(two, "\nand")]); got != cert+x {
		t.Errorf("after a certificate: %q", got)
	}
}

func TestChineseNumbers(t *testing.T) {
	for in, want := range map[string]string{
		"身份证11010519491231002X。":           "身份证[PII:CN_RESIDENT_ID_1]。",
		"id 11010519491231002x":            "id [PII:CN_RESIDENT_ID_1]",
		"电话+86 138 0013 8000":              "电话[PII:PHONE_CN_1]",
		"0086-13800138000, +8613800138000": "[PII:PHONE_CN_1], [PII:PHONE_CN_2]",
		"卡号4111111111111111，谢谢":            "卡号[PII:CREDIT_CARD_1]，谢谢",
		"我的邮箱是ana@example.com":             "我的邮箱是[PII:EMAIL_1]",
	} {
		if got := redacted(t, in); got != want {
			t.Errorf("%q: %q", in, got)
		}
	}
	in := engine(t, nil).Inspect(chatBody("11010519491231002X: epilepsia"), EndpointChat)
	if !in.Art9 || in.PII[TypeChineseID] != 1 {
		t.Errorf("a resident id says who somebody is: %+v", in.PII)
	}
}

// Chinese has no blanks, so that numbers and keys touch the words. A key does not hide the number behind it.
func TestKeysAfterChinese(t *testing.T) {
	key := "sk-" + "abcdefghijklmnopqrstu1"
	for in, want := range map[string]string{
		"见" + key + "。":                      "见[PII:SECRET_KEY_1]。",
		"见" + key + "-4111111111111111":      "见[PII:CREDIT_CARD_1]",
		"«" + key + "»":                      "«[PII:SECRET_KEY_1]»",
		"第7 4111 1111 1111 1111":             "第[PII:CREDIT_CARD_1]",
		"客户电话+49 30 1234567 10.0.0.1":        "客户电话[PII:PHONE_1]",
		"密码是" + key + "xoxb-612345678 (ana)": "密码是[PII:PHONE_1] (ana)",
	} {
		if got := redacted(t, in); got != want {
			t.Errorf("%q: %q", in, got)
		}
	}
}

// What tools write in front of the lines of a key, and what stands after a key that was cut.
func TestPrivateKeysOfTools(t *testing.T) {
	const x = "[PII:SECRET_KEY_1]"
	r := rand.New(rand.NewSource(4))
	line := func() string { return random(r, letters, 64) }
	block := []string{"-----BEGIN PRIVATE KEY-----", line(), line(), random(r, letters, 20) + "==", "-----END PRIVATE KEY-----"}
	for name, prefix := range map[string]func(i int) string{
		"grep":    func(i int) string { return "certs/key.pem:" + strconv.Itoa(i) + ":" },
		"grep -A": func(int) string { return "key.pem-" },
		"compose": func(int) string { return "app_1  | " },
		"time":    func(i int) string { return "2024-01-01T00:00:0" + strconv.Itoa(i) + "Z " },
		"slashes": func(int) string { return "// " },
		"stars":   func(int) string { return " * " },
	} {
		var all []string
		for i, l := range block {
			all = append(all, prefix(i)+l)
		}
		text := strings.Join(all, "\n") + "\nend"
		if got := redacted(t, text); got != prefix(0)+x+"\nend" {
			t.Errorf("%s: %q", name, got)
		}
		text = strings.Join(all[:3], "\n") + "\n\nend of the file"
		if got := redacted(t, text); got != prefix(0)+x+"\n\nend of the file" {
			t.Errorf("%s, cut: %q", name, got)
		}
	}
	if got := redacted(t, strings.Join(block, "<br>")); got != x {
		t.Errorf("in HTML: %q", got)
	}
	code := strings.Repeat("def add(a, b):\n    return a + b\n", 50)
	cert := "-----BEGIN CERTIFICATE-----\n" + line() + "\n-----END CERTIFICATE-----\n"
	head := strings.Join(block[:3], "\n")
	for _, after := range []string{"\n\n" + code + cert, "\n\n" + cert, "\n\n" + code + "-----END CERTIFICATE-----"} {
		if got := redacted(t, head+after); got != x+after {
			t.Errorf("a cut key took what comes after it: %q", got[:min(len(got), 300)])
		}
	}
	if got := redacted(t, head+"\n"+strings.Join(block, "\n")); strings.Contains(got, block[1]) || strings.Contains(got, block[2]) {
		t.Errorf("two keys: %q", got)
	}
}

// A tool gets the value itself, not the way in which a document or a viewer wrote it.
func TestToolsGetPlainSecrets(t *testing.T) {
	r := rand.New(rand.NewSource(6))
	key := "-----BEGIN PRIVATE KEY-----\n" + random(r, letters, 64) + "\n" + random(r, letters, 30) + "==\n-----END PRIVATE KEY-----"
	doc, _ := json.Marshal(map[string]string{"content": key})
	var numbered strings.Builder
	for i, l := range strings.Split(key, "\n") {
		numbered.WriteString("     " + strconv.Itoa(i+1) + "→" + l + "\n")
	}
	quoted, _ := json.Marshal(string(doc))
	for _, c := range []struct{ seen, want string }{
		{string(doc), key}, {string(quoted), key}, {numbered.String(), key}, {key, key},
		{`{"password":"Hunter2\"xy\\99"}`, `Hunter2"xy\99`}, {`password='Hunter2\xy9'`, `Hunter2\xy9`}, {"DB_PASSWORD=Hunter2xy", "Hunter2xy"},
	} {
		red := NewRedactor()
		if red.Redact(c.seen); len(red.Map) != 1 {
			t.Fatalf("%q: %v", c.seen, red.Map)
		}
		const args = `{"path":"x","content":"[PII:SECRET_KEY_1]\n","command":"login --password=[PII:SECRET_KEY_1]"}`
		want := map[string]any{"path": "x", "content": c.want + "\n", "command": "login --password=" + c.want}
		check := func(how, got string) {
			t.Helper()
			var m map[string]any
			if err := json.Unmarshal([]byte(got), &m); err != nil || !reflect.DeepEqual(m, want) {
				t.Errorf("%s: %q: %v\n got %q\nwant %q", how, c.seen, err, m, want)
			}
		}
		check("whole", red.expand(args, Document))
		pieces, out := NewPieces(red), ""
		for i := range len(args) {
			out += pieces.Add("a", args[i:i+1], Document)
		}
		check("pieces", out+pieces.Rest("a"))
		tree := map[string]any{"type": "tool_use", "input": map[string]any{}}
		_ = json.Unmarshal([]byte(args), new(any))
		in := map[string]any{}
		_ = json.Unmarshal([]byte(args), &in)
		tree["input"] = in
		RehydrateJSON(red, tree)
		raw, _ := json.Marshal(tree["input"])
		check("tree", string(raw))
	}
	// A document inside the argument keeps the escapes.
	red := NewRedactor()
	red.Redact(string(doc))
	var m struct{ Content string }
	if err := json.Unmarshal([]byte(red.expand(`{"content":"{\"content\": \"[PII:SECRET_KEY_1]\"}"}`, Document)), &m); err != nil {
		t.Fatal(err)
	}
	var inner struct{ Content string }
	if err := json.Unmarshal([]byte(m.Content), &inner); err != nil || inner.Content != key {
		t.Errorf("%v %q", err, m.Content)
	}
}

// Every place writes quotes, backslashes and line breaks in its own way.
func TestSecretsFitTheirPlace(t *testing.T) {
	r := rand.New(rand.NewSource(8))
	l1, l2 := random(r, letters, 64), random(r, letters, 30)+"=="
	key := "-----BEGIN PRIVATE KEY-----\n" + l1 + "\n" + l2 + "\n-----END PRIVATE KEY-----"
	in := func(blanks string) string { return blanks + strings.ReplaceAll(key, "\n", "\n"+blanks) }
	js := func(v string) string { return escape(v) }
	const x = "[PII:SECRET_KEY_1]"
	const odd = `Xy9"Kd\72&mQ`
	for name, c := range map[string]struct {
		seen, answer string
		to           Place
		want         string
	}{
		"structured output":          {"DB_PASSWORD='" + odd + "'", `{"user":"app","secret":"` + x + `"}`, Text, `{"user":"app","secret":"` + js(odd) + `"}`},
		"structured output, key":     {key, `{"k":["` + x + `"]}`, Text, `{"k":["` + js(key) + `"]}`},
		"JSON in Markdown":           {key, "Here:\n```json\n{\"k\": \"" + x + "\"}\n```\nand " + x, Text, "Here:\n```json\n{\"k\": \"" + js(key) + "\"}\n```\nand " + key},
		"the value in prose":         {`{"password":"` + js(odd) + `"}`, "It is " + x + ".", Text, "It is " + odd + "."},
		"the document again":         {`{"password":"Xy9\u0026Kd72mQ"}`, `{"password":"` + x + `"}`, Text, `{"password":"Xy9\u0026Kd72mQ"}`},
		"a document in an argument":  {key, `{"content":"{\"private_key\": \"` + x + `\"}"}`, Document, `{"content":"` + js(`{"private_key": "`+js(key)+`"}`) + `"}`},
		"a list of variables":        {`{"env":["DB_PASSWORD=Xy9\u0026Kd72mQ"]}`, `{"command":"mysql --password='` + x + `'"}`, Document, `{"command":"mysql --password='Xy9&Kd72mQ'"}`},
		"the URL of a database":      {`{"url":"postgres://app:Xy9\u0026Kd72mQ@db:5432/app"}`, `{"command":"psql 'postgres://app:` + x + `@db:5432/app'"}`, Document, `{"command":"psql 'postgres://app:Xy9&Kd72mQ@db:5432/app'"}`},
		"the text of a log":          {`{"log":"up\npassword: Xy9\u0026Kd72mQ\n"}`, `{"command":"login ` + x + `"}`, Document, `{"command":"login Xy9&Kd72mQ"}`},
		"a variable of a shell":      {`{"password":"Xy9\u0026Kd\"72mQ"}`, `{"command":"PGPASSWORD=\"` + x + `\" psql"}`, Document, `{"command":"PGPASSWORD=\"` + js(js(`Xy9&Kd"72mQ`)) + `\" psql"}`},
		"source code":                {key, `{"content":"key = \"` + x + `\"\n"}`, Document, `{"content":"key = \"` + js(js(key)) + `\"\n"}`},
		"source code as it was":      {`password = "Xy9\"Kd72mQ"`, `{"old":"password = \"` + x + `\""}`, Document, `{"old":"` + js(`password = "Xy9\"Kd72mQ"`) + `"}`},
		"a block of YAML":            {"tls:\n  key: |\n" + in("    ") + "\n  replicas: 1", `{"content":"tls:\n  key: |\n    ` + x + `\n  replicas: 2\n"}`, Document, `{"content":"` + js("tls:\n  key: |\n"+in("    ")+"\n  replicas: 2\n") + `"}`},
		"the input of a custom tool": {`{"password":"Xy9\"Kd72\u0026mQ"}`, "mysql --password '" + x + "'", Argument, `mysql --password 'Xy9"Kd72&mQ'`},
	} {
		red := NewRedactor()
		if out := red.Redact(c.seen); len(red.Map) != 1 || red.Map[x] == "" {
			t.Errorf("%s: %q %v", name, out, red.Map)
			continue
		}
		if got := red.expand(c.answer, c.to); got != c.want {
			t.Errorf("%s:\n got %q\nwant %q", name, got, c.want)
		}
		p, got := NewPieces(red), ""
		for i := range len(c.answer) {
			got += p.Add("a", c.answer[i:i+1], c.to)
		}
		if got += p.Rest("a"); got != c.want {
			t.Errorf("%s, in pieces:\n got %q\nwant %q", name, got, c.want)
		}
	}
	red := NewRedactor()
	red.Redact(`{"password":"Xy9\"Kd72mQ"}`)
	out := RehydrateJSON(red, map[string]any{"output": []any{
		map[string]any{"type": "local_shell_call", "action": map[string]any{"command": []any{"mysql", "--password", x}}},
		map[string]any{"type": "custom_tool_call", "input": "mysql --password '" + x + "'"},
	}})
	if raw, _ := json.Marshal(out); strings.Count(string(raw), `Xy9\"Kd72mQ`) != 2 {
		t.Errorf("%s", raw)
	}
}

// The name of a secret can be next to its value, and not in the text.
func TestSecretsOfToolArguments(t *testing.T) {
	const long, x = "aB3xK9pLmN2qR7sT5vW1zYQwErTyUiOp", "[PII:SECRET_KEY_1]"
	for in, want := range map[string]string{
		`{"headers":{"Authorization":"Basic YW5hOkh1bnRlcjJ4eQ=="}}`:                         `{"headers":{"Authorization":"Basic ` + x + `"}}`,
		`{"headers":{"Authorization":"Token ` + long + `"}}`:                                 `{"headers":{"Authorization":"Token ` + x + `"}}`,
		`{"password":"Hunter2xy\n"}`:                                                         `{"password":"` + x + `\n"}`,
		`{"env":[{"name":"DB_PASSWORD","value":"Hunter2xy"}]}`:                               `{"env":[{"name":"DB_PASSWORD","value":"` + x + `"}]}`,
		`{"command":["mysql","--password","Hunter2xy","db"]}`:                                `{"command":["mysql","--password","` + x + `","db"]}`,
		`{"command":["curl","-u","ana:Hunter2xy","https://x.example.com"]}`:                  `{"command":["curl","-u","ana:` + x + `","https://x.example.com"]}`,
		`{"env":[{"name":"LOG_LEVEL","value":"debug12"}],"command":["id","-u","1000:1000"]}`: `{"env":[{"name":"LOG_LEVEL","value":"debug12"}],"command":["id","-u","1000:1000"]}`,
	} {
		body := map[string]any{"messages": []any{map[string]any{"role": "assistant", "tool_calls": []any{map[string]any{
			"id": "t", "type": "function", "function": map[string]any{"name": "f", "arguments": in}}}}}}
		out := engine(t, nil).Inspect(body, EndpointChat).Redacted["messages"].([]any)[0].(map[string]any)["tool_calls"].([]any)[0].(map[string]any)["function"].(map[string]any)["arguments"].(string)
		var got, exp any
		if json.Unmarshal([]byte(out), &got) != nil || json.Unmarshal([]byte(want), &exp) != nil || !reflect.DeepEqual(got, exp) {
			t.Errorf("%s\n got %s\nwant %s", in, out, want)
		}
	}
}

// What a provider reads itself has to arrive as it is, or it cannot fetch the image or call the tool.
func TestFieldsOfTheProvider(t *testing.T) {
	const file = "https://firebasestorage.googleapis.com/v0/b/app/o/cat.png?alt=media&token=4e2c1f0a-7b3d-4c58-9a16-0d9f8e7c6b5a"
	e := engine(t, nil)
	user := func(part map[string]any) []any {
		return []any{map[string]any{"role": "user", "content": []any{part}}}
	}
	for _, c := range []struct {
		ep   Endpoint
		body map[string]any
	}{
		{EndpointChat, map[string]any{"messages": user(map[string]any{"type": "image_url", "image_url": map[string]any{"url": file}})}},
		{EndpointMessages, map[string]any{"messages": user(map[string]any{"type": "image", "source": map[string]any{"type": "url", "url": file}})}},
		{EndpointResponses, map[string]any{"input": user(map[string]any{"type": "input_image", "image_url": file})}},
		{EndpointResponses, map[string]any{"input": user(map[string]any{"type": "input_file", "file_url": file})}},
		{EndpointResponses, map[string]any{"input": "hi", "tools": []any{map[string]any{
			"type": "mcp", "server_label": "crm", "server_url": "https://mcp.example.com/sse?token=aB3xK9pLmN2qR7sT5vW1z", "authorization": "glpat" + "-" + "aB3xK9pLmN2qR7sT5vW1",
			"headers": map[string]any{"Authorization": "Bearer aB3xK9pLmN2qR7sT5vW1z", "X-Api-Key": "aB3xK9pLmN2qR7sT5vW1z"},
		}}}},
	} {
		if in := e.Inspect(c.body, c.ep); !reflect.DeepEqual(in.Redacted, c.body) || len(in.PII) != 0 {
			t.Errorf("%v: %v", c.ep, in.Redacted)
		}
	}
	in := e.Inspect(map[string]any{"messages": user(map[string]any{"type": "text", "text": "see " + file})}, EndpointChat)
	if in.PII[TypeSecret] != 1 {
		t.Error("the same URL in a text is not for the provider")
	}
	in = e.Inspect(map[string]any{"messages": user(map[string]any{"type": "image_url", "image_url": map[string]any{"url": "https://x.example.com/a?mail=ana@example.com"}})}, EndpointChat)
	if in.PII[TypeEmail] != 1 {
		t.Error("personal data in a URL is still redacted")
	}
}

// A match can reach over an image that was left out of the text.
func TestSecretAroundMedia(t *testing.T) {
	png := base64.StdEncoding.EncodeToString(append([]byte("\x89PNG\r\n\x1a\n\x00\x00\x00\rIHDR"), strings.Repeat("\x00\x01\x02\xff", 100)...))
	in := engine(t, nil).Inspect(chatBody("password=Abc123;base64,"+png+")TAIL99 x"), EndpointChat)
	if got := in.Redacted["messages"].([]any)[0].(map[string]any)["content"]; got != "password=[PII:SECRET_KEY_1] x" {
		t.Errorf("%q", got)
	}
}

// The name of a field is not in its text: {"password": "..."} in the input of a tool.
func TestSecretsByFieldName(t *testing.T) {
	e := engine(t, nil)
	args := func(m map[string]any) map[string]any {
		return map[string]any{"messages": []any{map[string]any{"role": "assistant", "content": []any{
			map[string]any{"type": "tool_use", "id": "t1", "name": "login", "input": m},
		}}}}
	}
	in := e.Inspect(args(map[string]any{"password": "Hunter2xy", "user": "root1234", "note": "Hunter2xy", "token": "abc", "pwd": "/home/user/p1"}), EndpointMessages)
	want := args(map[string]any{"password": "[PII:SECRET_KEY_1]", "user": "root1234", "note": "Hunter2xy", "token": "abc", "pwd": "/home/user/p1"})
	if !reflect.DeepEqual(in.Redacted, want) || in.PII[TypeSecret] != 1 {
		t.Errorf("%v %v", in.Redacted, in.PII)
	}
	call := func(a string) map[string]any {
		return map[string]any{"messages": []any{map[string]any{"role": "assistant", "tool_calls": []any{
			map[string]any{"id": "c1", "type": "function", "function": map[string]any{"name": "login", "arguments": a}},
		}}}}
	}
	if in := e.Inspect(call(`{"password":"Hunter2xy"}`), EndpointChat); !reflect.DeepEqual(in.Redacted, call(`{"password":"[PII:SECRET_KEY_1]"}`)) {
		t.Errorf("%v", in.Redacted)
	}
}

// What the first pass finds is still found, with a type that says as much.
func FuzzSecrets(f *testing.F) {
	for _, s := range []string{
		"password: Abc-612345678", "token=ana@example.com-x9Y8z7w6v5u4", "xoxb-12345678Z-abcdefghij", "curl -u 612345678:12345678Z",
		"-----BEGIN PRIVATE KEY-----\nES9121000418450200051332AAAAAAAAAAAAAAAAAAAA\n-----END PRIVATE KEY-----", "密码是4111111111111111", "Bearer 1.2.3.4", "<password>612345678x</password>", "The password for ana@example.com is 612345678", `["--password","612345678"]`, "A_PASS=ana@example.com;x",
		`{\"password\":\"Hunter2xy\"}`, "password=a&b=c;d=e,f", "Authorization: Basic",
	} {
		f.Add(s)
	}
	f.Fuzz(func(t *testing.T, s string) {
		all, last := DetectPII(s), 0
		for _, x := range all {
			if x.Start < last || x.End <= x.Start || x.End > len(s) {
				t.Fatalf("bad offsets %+v in %q", all, s)
			}
			last = x.End
		}
		for _, x := range appendPersonal(nil, s, false) {
			if !slices.ContainsFunc(all, func(y Finding) bool {
				return y.Start <= x.Start && y.End >= x.End && (!identifies(x.Type) || identifies(y.Type))
			}) {
				t.Fatalf("%+v of %q is lost in %+v", x, s, all)
			}
		}
		redacted(t, s)
	})
}
