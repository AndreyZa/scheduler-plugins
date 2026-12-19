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

import (
	"context"
	"fmt"
	"strconv"
	"strings"

	"github.com/redis/go-redis/v9"
)

// redisNodeMetricsKeyPrefix matches the agent's node:metrics:<node> hash
// family (metrics-agent/pkg/redisclient, docs §3.2) — the per-node aggregate
// meant for the scheduler's hot-path read, as opposed to job:metrics:* which
// is analysis-only.
const redisNodeMetricsKeyPrefix = "node:metrics:"

// redisMetricsSource reads the current PressureVector for every node from
// Redis, replacing the MVP's single node-metrics.json file. The agent writes
// each dimension already normalized to [0,1] where that's honest (docs §3.1:
// "нормализовать в единый PressureVector перед записью в Redis"): LLC as
// miss ratio, IO as the PSI io.pressure stall share (field io_pressure — NOT
// raw io_iops, which has no honest [0,1] scale without a per-device
// max-IOPS calibration), and Net as net_pressure — the summed pod rx+tx rate
// normalized by the stand's NET_REFERENCE_MBPS calibration (`make
// netcheck-run`, docs §3.4). On an uncalibrated stand the agent writes
// net_pressure=0, i.e. the Net dimension is off at the source; ablation
// (excluding Net from the score on purpose) is a weights.json edit
// ({"net": 0}), not a code path. Raw net_bw stays analysis-only. loadAll
// converts everything to this package's 0-100 pressure scale, defensively
// clamping to [0,1] first so one bad upstream value can't blow up the
// score's dot product.
type redisMetricsSource struct {
	rdb *redis.Client
}

// redisOptions собирает параметры подключения. Пустой пароль — подключение
// без AUTH, как было до 19.12.2026. С паролем клиент входит пользователем
// default явно: такой вход Redis принимает и пока пароль на сервере не
// включён (у default без пароля подходит любой), поэтому планировщик
// выкатывают раньше, чем закрывают Redis, и без простоя. Перевод строки в
// конце (Secret, записанный через echo) отбрасывается.
func redisOptions(addr, password string) *redis.Options {
	o := &redis.Options{Addr: addr}
	if password = strings.TrimRight(password, "\r\n"); password != "" {
		o.Username = "default"
		o.Password = password
	}
	return o
}

func newRedisMetricsSource(addr, password string) *redisMetricsSource {
	return &redisMetricsSource{rdb: redis.NewClient(redisOptions(addr, password))}
}

// loadAll scans all node:metrics:<node> keys and returns the parsed
// nodeMetrics map. Uses SCAN (not KEYS) so a large node count doesn't block
// Redis's single-threaded command loop.
func (r *redisMetricsSource) loadAll(ctx context.Context) (nodeMetrics, error) {
	out := make(nodeMetrics)

	iter := r.rdb.Scan(ctx, 0, redisNodeMetricsKeyPrefix+"*", 0).Iterator()
	for iter.Next(ctx) {
		key := iter.Val()
		nodeName := strings.TrimPrefix(key, redisNodeMetricsKeyPrefix)
		if nodeName == key || nodeName == "" {
			continue // shouldn't happen given the SCAN pattern, but don't let a stray key panic on empty node name
		}

		fields, err := r.rdb.HGetAll(ctx, key).Result()
		if err != nil {
			return nil, fmt.Errorf("HGETALL %s: %w", key, err)
		}
		if p, ok := pressureFromFields(fields); ok {
			out[nodeName] = p
		}
	}
	if err := iter.Err(); err != nil {
		return nil, fmt.Errorf("scan %s*: %w", redisNodeMetricsKeyPrefix, err)
	}

	return out, nil
}

// pressureFromFields turns one node:metrics hash into a nodePressure.
// ok=false for an empty hash: the key expired between SCAN and HGETALL (the
// agent's TTL is 30s), and HGETALL of a missing key is an empty map, not an
// error. Taking it as "all dimensions are 0" would give the node zero
// pressure, i.e. the BEST score — precisely the node whose agent stopped
// writing. Leaving it out makes Score() treat it as a node without fresh
// metrics (neutral score).
func pressureFromFields(fields map[string]string) (nodePressure, bool) {
	if len(fields) == 0 {
		return nodePressure{}, false
	}
	return nodePressure{
		LLC:  parsePressureField(fields["llc_miss_rate"]) * 100,
		NUMA: parsePressureField(fields["numa_remote_ratio"]) * 100,
		Net:  parsePressureField(fields["net_pressure"]) * 100,
		IO:   parsePressureField(fields["io_pressure"]) * 100,
	}, true
}

// parsePressureField parses one Redis hash field as a float and clamps it to
// [0,1] — see redisMetricsSource's doc comment for why the clamp is needed.
func parsePressureField(raw string) float64 {
	v, err := strconv.ParseFloat(raw, 64)
	if err != nil {
		return 0
	}
	switch {
	case v < 0:
		return 0
	case v > 1:
		return 1
	default:
		return v
	}
}

func (r *redisMetricsSource) Close() error { return r.rdb.Close() }
