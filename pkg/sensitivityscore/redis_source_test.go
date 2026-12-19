/*
Copyright 2026 Andrey Zavilgelsky.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package sensitivityscore

import "testing"

func TestRedisOptions(t *testing.T) {
	cases := []struct {
		name, given, wantUser, want string
	}{
		{"no password, no AUTH", "", "", ""},
		{"password, explicit default user", "abc123", "default", "abc123"},
		{"trailing newline from Secret dropped", "abc123\n", "default", "abc123"},
		{"newlines only, treated as empty", "\r\n", "", ""},
	}
	for _, c := range cases {
		o := redisOptions("redis:6379", c.given)
		if o.Addr != "redis:6379" || o.Username != c.wantUser || o.Password != c.want {
			t.Errorf("%s: Addr=%q Username=%q, password matched: %v", c.name, o.Addr, o.Username, o.Password == c.want)
		}
	}
}
