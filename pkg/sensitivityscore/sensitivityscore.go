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

// Package sensitivityscore implements a Score extension point plugin that
// ranks nodes by interference risk between a job's declared sensitivity
// profile and each node's current measured pressure — the formal task model
// Z = {G, R, S} from the dissertation, where S = (LLC, NUMA, Net, IO) ∈ [0,1]^4.
//
// This is a direct extension of the working MVP (single "noise" scalar +
// JSON-file reload) to the full four-dimensional sensitivity vector. Node
// pressure now comes from Redis (metrics-agent's node:metrics:<node> hashes,
// docs §3.2) instead of the MVP's node-metrics.json ConfigMap file — see
// redis_source.go — but the reload-on-a-ticker structure is unchanged, and
// weights still come from a ConfigMap file (weightsFilePath below) since
// ablation runs (docs §2.1: "что если убрать NUMA из score") are meant to be
// a ConfigMap edit, unrelated to the live metrics pipeline.
package sensitivityscore

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"sync"
	"time"

	v1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/klog/v2"
	fwk "k8s.io/kube-scheduler/framework"
)

const Name = "SensitivityScore"
const NoSensitivityName = "SensitivityScoreNoSensitivity"
const NoBaseName = "SensitivityScoreNoBase"
const MaxPressureName = "CalibratedMaxPressure"

const (
	variantNoSensitivity = "ss-no-sensitivity"
	variantNoBase        = "ss-no-base"
	variantMaxPressure   = "max-pressure"
	aggregationSum       = "sum"
	aggregationMax       = "max"
)

// Annotation keys a job uses to declare its own sensitivity profile S_job.
// Values are "high" | "medium" | "low" (mapped to 1.0 / 0.5 / 0.0), matching
// the MVP's boolean annotation but extended from one dimension to four.
const (
	annoLLC  = "scheduling.phd/sensitivity-llc"
	annoNUMA = "scheduling.phd/sensitivity-numa"
	annoNet  = "scheduling.phd/sensitivity-net"
	annoIO   = "scheduling.phd/sensitivity-io"
)

// redisAddrEnv - адрес Redis для чтения node:metrics:* (тот же backend, куда
// пишет metrics-agent, см. REDIS_ADDR в metrics-agent/cmd/agent/main.go).
const redisAddrEnv = "REDIS_ADDR"

// defaultRedisAddr используется, если redisAddrEnv не задан — тот же дефолт,
// что и у агента.
const defaultRedisAddr = "redis.sensitivityscore-system.svc.cluster.local:6379"

// redisPasswordEnv — пароль Redis (в поде — из Secret). Пусто —
// подключение без AUTH, см. redisOptions.
const redisPasswordEnv = "REDIS_PASSWORD"

// weightsFilePath - путь к файлу с весами измерений S, тоже монтируется через
// ConfigMap, тоже перечитывается тем же тикером. Отдельный файл, а не часть
// node-metrics.json, чтобы менять веса (абляция) не задевая пайплайн метрик.
// var, а не const, только ради тестов reloadWeights (подменяют путь на
// временный файл); в рантайме не переопределяется.
var weightsFilePath = "/etc/sensitivity/weights.json"

// refreshInterval - как часто перечитывать оба файла.
const refreshInterval = 10 * time.Second

// metricsMaxAge - сколько можно жить на последнем удачном чтении Redis. Равен
// TTL ключей агента (30 с, metrics-agent/pkg/redisclient): пока Redis отвечает,
// устаревшие узлы исчезают из кэша сами, по истечении ключа. Когда Redis не
// отвечает, истекать нечему, и без этого предела плагин неограниченно долго
// раскладывал бы поды по давлению на момент отказа.
const metricsMaxAge = 30 * time.Second

// metricsSource - откуда reloadMetrics берёт давление узлов (Redis; в тестах -
// подставной источник).
type metricsSource interface {
	loadAll(ctx context.Context) (nodeMetrics, error)
	Close() error
}

// nodePressure - "давление" на ноде по каждому измерению S, 0-100 на каждой
// оси (100 = "на ноде уже интенсивная нагрузка именно по этому измерению").
// Раньше был один float64 ("noise"); теперь по одному на LLC/NUMA/Net/IO,
// чтобы job с разным профилем чувствительности получали разный score на
// одной и той же ноде.
type nodePressure struct {
	LLC  float64 `json:"llc"`
	NUMA float64 `json:"numa"`
	Net  float64 `json:"net"`
	IO   float64 `json:"io"`
}

// nodeMetrics - имя ноды -> nodePressure, загружается из Redis
// (node:metrics:<node> hashes, см. redis_source.go) на каждый тик
// refreshLoop.
type nodeMetrics map[string]nodePressure

// weights - вес каждого измерения, [0, +inf); четвёрка осей, используется
// и для базовой, и для чувствительностной части scoreWeights.
type weights struct {
	LLC  float64 `json:"llc"`
	NUMA float64 `json:"numa"`
	Net  float64 `json:"net"`
	IO   float64 `json:"io"`
}

// scoreWeights - цена осей в скор-функции, двумя слагаемыми на ось:
//
//	вклад оси = (base + sensitivity * s_job) * pressure
//
// base — базовая цена: платит ЛЮБАЯ задача на узле независимо от её
// декларации (эмпирика STAGE: iowait дискового шторма замедляет все задачи
// узла на ~единицу давления * base, даже с sensitivity-io: low);
// sensitivity — надбавка чувствительной задачи (прежняя, единственная до
// калибровки, часть скоринга). Хранится отдельным файлом (ConfigMap),
// чтобы абляции и калибровка стенда были правкой конфига, а не кода.
//
// Формат файла: {"base": {"llc": 0, ...}, "sensitivity": {"llc": 1, ...}};
// легаси-формат {"llc": 1.0, ...} читается как sensitivity с base=0 —
// поведение до этого изменения.
type scoreWeights struct {
	Base        weights `json:"base"`
	Sens        weights `json:"sensitivity"`
	Aggregation string  `json:"aggregation"`
}

func defaultWeights() scoreWeights {
	return scoreWeights{
		Sens:        weights{LLC: 1.0, NUMA: 1.0, Net: 1.0, IO: 1.0},
		Aggregation: aggregationSum,
	}
}

func defaultWeightsForVariant(variant string) scoreWeights {
	w := defaultWeights()
	switch variant {
	case variantNoSensitivity, variantMaxPressure:
		w.Base, w.Sens = w.Sens, weights{}
	case variantNoBase:
		w.Base = weights{}
	}
	if variant == variantMaxPressure {
		w.Aggregation = aggregationMax
	}
	return w
}

// parseWeights разбирает weights.json в обоих форматах (см. scoreWeights).
func parseWeights(data []byte) (scoreWeights, error) {
	var probe struct {
		Base *weights `json:"base"`
		Sens *weights `json:"sensitivity"`
	}
	if err := json.Unmarshal(data, &probe); err != nil {
		return scoreWeights{}, err
	}
	if probe.Base != nil || probe.Sens != nil {
		out := scoreWeights{Aggregation: aggregationSum}
		if probe.Base != nil {
			out.Base = *probe.Base
		}
		if probe.Sens != nil {
			out.Sens = *probe.Sens
		}
		return out, nil
	}
	var flat weights
	if err := json.Unmarshal(data, &flat); err != nil {
		return scoreWeights{}, err
	}
	return scoreWeights{Sens: flat, Aggregation: aggregationSum}, nil
}

// parseWeightDocument добавляет необязательные named variants к существующему
// формату. Корневые base/sensitivity по-прежнему описывают основной плагин;
// каждый variant имеет собственные веса и агрегацию sum|max.
func parseWeightDocument(data []byte) (scoreWeights, map[string]scoreWeights, error) {
	root, err := parseWeights(data)
	if err != nil {
		return scoreWeights{}, nil, err
	}
	var doc struct {
		Variants map[string]scoreWeights `json:"variants"`
	}
	if err := json.Unmarshal(data, &doc); err != nil {
		return scoreWeights{}, nil, err
	}
	for name, w := range doc.Variants {
		if w.Aggregation == "" {
			w.Aggregation = aggregationSum
		}
		if w.Aggregation != aggregationSum && w.Aggregation != aggregationMax {
			return scoreWeights{}, nil, fmt.Errorf("variant %s: unsupported aggregation %q", name, w.Aggregation)
		}
		baseSum := w.Base.LLC + w.Base.NUMA + w.Base.Net + w.Base.IO
		sensSum := w.Sens.LLC + w.Sens.NUMA + w.Sens.Net + w.Sens.IO
		if baseSum+sensSum == 0 {
			return scoreWeights{}, nil, fmt.Errorf("variant %s: all weights are zero", name)
		}
		if w.Aggregation == aggregationMax && baseSum == 0 {
			return scoreWeights{}, nil, fmt.Errorf("variant %s: max aggregation requires non-zero base weights", name)
		}
		doc.Variants[name] = w
	}
	return root, doc.Variants, nil
}

// SensitivityScore - плагин с in-memory кэшем метрик и весов; метрики берутся
// из Redis, веса — из файла, оба обновляются периодическим тикером (Score()
// сам никогда не делает сетевых вызовов — читает только кэш).
type SensitivityScore struct {
	handle     fwk.Handle
	redis      metricsSource
	name       string
	variantKey string

	mu      sync.RWMutex
	metrics nodeMetrics
	// Время последнего удачного чтения Redis, см. metricsMaxAge.
	metricsAt time.Time
	weights   scoreWeights
	// Первая успешная загрузка весов логируется всегда, даже если веса
	// совпали с дефолтными (см. reloadWeights).
	weightsLogged bool
}

var _ fwk.ScorePlugin = &SensitivityScore{}

func (s *SensitivityScore) Name() string {
	if s.name == "" {
		return Name
	}
	return s.name
}

// Score - формализация Z = {G, R, S} из §2.1 плана: score = 100 -
// dot(S_job, Pressure_node) * weight, без сетевых вызовов (кэш уже в памяти).
func (s *SensitivityScore) Score(
	ctx context.Context,
	state fwk.CycleState,
	pod *v1.Pod,
	nodeInfo fwk.NodeInfo,
) (int64, *fwk.Status) {
	nodeName := nodeInfo.Node().Name

	s.mu.RLock()
	pressure, known := s.metrics[nodeName]
	w := s.weights
	s.mu.RUnlock()

	jobProfile := extractSensitivityVector(pod.Annotations)

	if !known {
		// Нода без свежих метрик (агент на ней не пишет, или node:metrics
		// истёк по TTL). Раньше такая нода получала нулевое давление и,
		// как следствие, максимальный score — т.е. все чувствительные поды
		// стягивались ровно на ту ноду, где метрик-пайплайн сломан.
		// Нейтральная середина шкалы не выделяет её ни в лучшую, ни в
		// худшую сторону: выбор отдаётся нодам с известным давлением и
		// остальным плагинам score-фазы.
		neutral := (fwk.MinNodeScore + fwk.MaxNodeScore) / 2
		klog.V(4).InfoS(s.Name()+".Score: no fresh metrics for node, neutral score",
			"pod", pod.Name, "node", nodeName, "score", neutral)
		return neutral, nil
	}

	score := interferenceScore(jobProfile, pressure, w)

	// Уровень 4: строка пишется на каждую пару под x узел. На обычном уровне
	// журнала она вытесняла из него всё остальное, включая строку о загрузке
	// весов, которую ждёт предстартовая проверка серии.
	klog.V(4).InfoS(s.Name()+".Score called",
		"pod", pod.Name, "node", nodeName,
		"jobProfile", jobProfile, "pressure", pressure, "score", score)

	return score, nil
}

// interferenceScore - чистая скор-функция (без кэшей и логов, тестируема
// отдельно): 100 − нормированная интерференция, где вклад каждой оси =
// (base + sensitivity*s_job) * pressure. Net участвует наравне с остальными
// осями (net_pressure нормализован калибровкой NET_REFERENCE_MBPS, см.
// redis_source.go); неоткалиброванная/ненужная ось выключается нулями в
// ОБЕИХ частях весов — тогда она не входит ни в сумму, ни в знаменатель,
// и вклад остальных осей не разбавляется.
func interferenceScore(s sensitivityVector, p nodePressure, w scoreWeights) int64 {
	axis := func(base, sens, sv, pv float64) float64 {
		return (base + sens*sv) * pv
	}
	llc := axis(w.Base.LLC, w.Sens.LLC, s.LLC, p.LLC)
	numa := axis(w.Base.NUMA, w.Sens.NUMA, s.NUMA, p.NUMA)
	net := axis(w.Base.Net, w.Sens.Net, s.Net, p.Net)
	io := axis(w.Base.IO, w.Sens.IO, s.IO, p.IO)

	var normalized float64
	if w.Aggregation == aggregationMax {
		// CalibratedMaxPressure: избегаем самой дорогой измеренной оси,
		// а не суммы. no-S и max обязаны получать один и тот же base-вектор.
		interference := max(llc, numa, net, io)
		maxAxis := max(
			w.Base.LLC+w.Sens.LLC,
			w.Base.NUMA+w.Sens.NUMA,
			w.Base.Net+w.Sens.Net,
			w.Base.IO+w.Sens.IO,
		) * 100
		if maxAxis > 0 {
			normalized = interference / maxAxis
		}
	} else {
		interference := llc + numa + net + io
		// Знаменатель — теоретический максимум: все участвующие оси горячие
		// (pressure=100) у полностью чувствительной задачи (s=1).
		maxPossible := (w.Base.LLC + w.Sens.LLC + w.Base.NUMA + w.Sens.NUMA +
			w.Base.Net + w.Sens.Net + w.Base.IO + w.Sens.IO) * 100
		if maxPossible > 0 {
			normalized = interference / maxPossible // в [0,1] при разумных весах
		}
	}

	score := int64(100 - normalized*100)
	if score < fwk.MinNodeScore {
		score = fwk.MinNodeScore
	}
	if score > fwk.MaxNodeScore {
		score = fwk.MaxNodeScore
	}
	return score
}

func (s *SensitivityScore) ScoreExtensions() fwk.ScoreExtensions {
	return nil
}

// sensitivityVector - S_job = (llc, numa, net, io) ∈ [0,1]^4, распарсенный
// из аннотаций пода. Поля публичные (с json-тегами, как у nodePressure) —
// иначе структурное логирование klog (использует encoding/json для
// нестроковых значений) молча отбрасывает непубличные поля и печатает
// пустой jobProfile={} в логах, что и произошло в первой версии этого файла.
type sensitivityVector struct {
	LLC  float64 `json:"llc"`
	NUMA float64 `json:"numa"`
	Net  float64 `json:"net"`
	IO   float64 `json:"io"`
}

// extractSensitivityVector читает аннотации scheduling.phd/sensitivity-*
// (high|medium|low -> 1.0|0.5|0.0), см. константы annoLLC и т.д. выше.
// Совместимо по духу со старой sensitivityAnnotation ("true"/остальное), но
// на 4 отдельных измерения вместо одного bool.
func extractSensitivityVector(annotations map[string]string) sensitivityVector {
	get := func(key string) float64 {
		switch annotations[key] {
		case "high":
			return 1.0
		case "medium":
			return 0.5
		default: // "low", "", или что угодно нераспознанное — не чувствителен
			return 0.0
		}
	}
	return sensitivityVector{
		LLC:  get(annoLLC),
		NUMA: get(annoNUMA),
		Net:  get(annoNet),
		IO:   get(annoIO),
	}
}

// New - конструктор основного профиля. Аргументы плагина не используются:
// конфигурация целиком через REDIS_ADDR и weightsFilePath/ConfigMap.
func New(ctx context.Context, obj runtime.Object, h fwk.Handle) (fwk.Plugin, error) {
	return newPlugin(ctx, obj, h, Name, "")
}

// NewNoSensitivity — калиброванная сумма без вектора S (base-only).
func NewNoSensitivity(ctx context.Context, obj runtime.Object, h fwk.Handle) (fwk.Plugin, error) {
	return newPlugin(ctx, obj, h, NoSensitivityName, variantNoSensitivity)
}

// NewNoBase — только надбавка чувствительности, без базовой цены оси.
func NewNoBase(ctx context.Context, obj runtime.Object, h fwk.Handle) (fwk.Plugin, error) {
	return newPlugin(ctx, obj, h, NoBaseName, variantNoBase)
}

// NewMaxPressure — калиброванное избегание максимальной цены давления.
func NewMaxPressure(ctx context.Context, obj runtime.Object, h fwk.Handle) (fwk.Plugin, error) {
	return newPlugin(ctx, obj, h, MaxPressureName, variantMaxPressure)
}

func newPlugin(ctx context.Context, _ runtime.Object, h fwk.Handle, name, variant string) (fwk.Plugin, error) {
	addr := os.Getenv(redisAddrEnv)
	if addr == "" {
		addr = defaultRedisAddr
	}

	s := &SensitivityScore{
		handle:     h,
		redis:      newRedisMetricsSource(addr, os.Getenv(redisPasswordEnv), os.Getenv(allowSyntheticEnv) == "true"),
		name:       name,
		variantKey: variant,
		metrics:    make(nodeMetrics),
		weights:    defaultWeightsForVariant(variant),
	}

	go s.refreshLoop(ctx)
	return s, nil
}

// refreshLoop - раз в refreshInterval перечитывает метрики (Redis) и веса
// (файл). Один тикер на оба источника — они не связаны, но разводить их на
// два отдельных горутин-цикла ради разной частоты обновления пока не нужно.
func (s *SensitivityScore) refreshLoop(ctx context.Context) {
	s.reloadMetrics(ctx)
	s.reloadWeights()

	ticker := time.NewTicker(refreshInterval)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			s.redis.Close()
			return
		case <-ticker.C:
			s.reloadMetrics(ctx)
			s.reloadWeights()
		}
	}
}

func (s *SensitivityScore) reloadMetrics(ctx context.Context) {
	s.reloadMetricsAt(ctx, time.Now())
}

func (s *SensitivityScore) reloadMetricsAt(ctx context.Context, now time.Time) {
	// Срок на чтение: цикл обновления не должен застревать на повторах
	// клиента дольше одного своего шага.
	loadCtx, cancel := context.WithTimeout(ctx, refreshInterval)
	m, err := s.redis.loadAll(loadCtx)
	cancel()
	if err != nil {
		klog.ErrorS(err, "failed to load node metrics from redis")
		// Короткий сбой переживаем на последних валидных метриках, плагин не
		// роняем. Дольше metricsMaxAge они уже не «последние», а чужие: кэш
		// очищается, и Score() отдаёт всем узлам нейтральную оценку - как
		// узлу, чей агент перестал писать.
		s.mu.Lock()
		if len(s.metrics) > 0 && now.Sub(s.metricsAt) > metricsMaxAge {
			klog.InfoS("node metrics are stale, dropping them: neutral scores until redis is back",
				"age", now.Sub(s.metricsAt).Round(time.Second), "nodes", len(s.metrics))
			s.metrics = make(nodeMetrics)
		}
		s.mu.Unlock()
		return
	}

	s.mu.Lock()
	s.metrics = m
	s.metricsAt = now
	s.mu.Unlock()
}

// reloadWeights читает веса измерений; при отсутствии/ошибке файла тихо
// остаётся на последних валидных весах (по умолчанию — defaultWeights()),
// а не роняет плагин — веса менее критичны, чем метрики, и отсутствие файла
// на первом старте (до применения ConfigMap) не должно ронять scheduler.
func (s *SensitivityScore) reloadWeights() {
	data, err := os.ReadFile(weightsFilePath)
	if err != nil {
		return // нет файла весов — остаёмся на дефолтных/предыдущих валидных
	}

	w, variants, err := parseWeightDocument(data)
	if err != nil {
		klog.ErrorS(err, "failed to parse sensitivity weights file")
		return
	}
	if s.variantKey != "" {
		var ok bool
		w, ok = variants[s.variantKey]
		if !ok {
			klog.ErrorS(fmt.Errorf("variant %s is missing", s.variantKey),
				"failed to select sensitivity weight variant", "plugin", s.Name())
			return
		}
	}

	s.mu.Lock()
	// Первая успешная загрузка логируется ВСЕГДА, дальше — только на смену
	// (файл перечитывается каждые refreshInterval). Раньше условием была одна
	// лишь смена, и веса, совпавшие с defaultWeights() (а это ровно легаси-
	// формат {"llc":1,"numa":1,"net":1,"io":1}), не печатали ничего никогда:
	// preflight серии ждёт эту строку и падал с «образ без parseWeights?» на
	// исправном планировщике (scripts/run-series.sh в соседнем репозитории).
	first := !s.weightsLogged
	changed := w != s.weights
	s.weights = w
	s.weightsLogged = true
	s.mu.Unlock()
	if first || changed {
		// По этой строке на живом кластере видно, что калибровка доехала.
		klog.InfoS("sensitivity weights loaded",
			"plugin", s.Name(), "variant", s.variantKey,
			"base", w.Base, "sensitivity", w.Sens, "aggregation", w.Aggregation)
	}
}
