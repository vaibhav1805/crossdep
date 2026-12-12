package readers

import (
	"testing"

	"github.com/vaibhav1805/crossdep/internal/model"
)

// A host taken from an environment variable with a default, then used in
// calls: the calls become caller code links and matching routes in the target
// become handler code links (robot-shop's payment service works this way).
func TestCodeLiteralsCallsThroughAddressVariable(t *testing.T) {
	sc := setup(t, map[string]string{
		"payment/requirements.txt": "flask\nrequests\n",
		"payment/payment.py": "import os, requests\n" +
			"USER = os.getenv('USER_HOST', 'user')\n" +
			"CART = os.getenv('CART_HOST', 'cart')\n" +
			"def pay(id):\n" +
			"    req = requests.get('http://{user}:8080/check/{id}'.format(user=USER, id=id))\n" +
			"    print(USER)\n" +
			"    req = requests.delete('http://{cart}:8080/cart/{id}'.format(cart=CART, id=id))\n",
		"user/package.json": `{"name":"user"}`,
		"user/server.js":    "const app = express();\napp.get('/login', h);\napp.get('/check/:id', (req, res) => {});\n",
		"cart/package.json": `{"name":"cart"}`,
		"cart/server.js":    "const app = express();\napp.get('/cart/:id', a);\napp.delete('/cart/:id', b);\n",
	})
	b := read(t, CodeLiterals{}, sc)
	got := map[string]int{}
	for _, r := range b.CodeRefs {
		got[r.To+" "+r.Role+" "+r.File] = r.Line
	}
	want := map[string]int{
		"user " + model.RoleCaller + " payment/payment.py": 5,
		"user " + model.RoleHandler + " user/server.js":    3,
		"cart " + model.RoleCaller + " payment/payment.py": 7,
		"cart " + model.RoleHandler + " cart/server.js":    3, // the DELETE route, not GET
	}
	for k, line := range want {
		if got[k] != line {
			t.Errorf("%s: line %d, want %d (all: %v)", k, got[k], line, got)
		}
	}
	if len(b.CodeRefs) != len(want) {
		t.Errorf("print(USER) is not a call: got %d refs %v", len(b.CodeRefs), got)
	}
}
