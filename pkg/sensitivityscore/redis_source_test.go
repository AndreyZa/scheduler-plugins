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

// A node whose agent fell back to generated LLC values must not be scored as
// if it were measured: it is left out (neutral score), unless the stand
// explicitly opts in. Other approximation tags describe real measurements.
func TestNodePressureFromSkipsSyntheticMetrics(t *testing.T) {
	measured := map[string]string{"llc_miss_rate": "0.5", "io_pressure": "0.25"}
	synthetic := map[string]string{"llc_miss_rate": "0.5", "io_pressure": "0.25", "approximation": "synthetic-devbox"}
	hostSide := map[string]string{"llc_miss_rate": "0.5", "approximation": "host-side"}

	if p, ok, skipped := nodePressureFrom(measured, false); !ok || skipped || p.LLC != 50 || p.IO != 25 {
		t.Errorf("measured: p=%+v ok=%v skipped=%v", p, ok, skipped)
	}
	if _, ok, skipped := nodePressureFrom(synthetic, false); ok || !skipped {
		t.Errorf("synthetic metrics were scored as measured: ok=%v skipped=%v", ok, skipped)
	}
	if p, ok, skipped := nodePressureFrom(synthetic, true); !ok || skipped || p.LLC != 50 {
		t.Errorf("opt-in must keep synthetic metrics: p=%+v ok=%v skipped=%v", p, ok, skipped)
	}
	if _, ok, skipped := nodePressureFrom(hostSide, false); !ok || skipped {
		t.Errorf("host-side approximation is a measurement: ok=%v skipped=%v", ok, skipped)
	}
	// An expired key is "no metrics", not "synthetic".
	if _, ok, skipped := nodePressureFrom(map[string]string{}, false); ok || skipped {
		t.Errorf("empty hash: ok=%v skipped=%v", ok, skipped)
	}
}
