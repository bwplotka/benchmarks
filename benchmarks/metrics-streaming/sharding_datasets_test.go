// Copyright (c) Bartłomiej Płotka @bwplotka
// Licensed under the Apache License 2.0.

package metricsstreaming

import (
	"encoding/binary"
	"encoding/hex"
	"fmt"
	"math/rand/v2"
	"slices"
	"strconv"
	"sync"
	"testing"

	colmetricsv1 "github.com/bwplotka/benchmarks/benchmarks/metrics-streaming/io/opentelemetry/proto/collector/metrics/v1"
	metricsv1 "github.com/bwplotka/benchmarks/benchmarks/metrics-streaming/io/opentelemetry/proto/metrics/v1"
	"github.com/efficientgo/core/testutil"
	"github.com/prometheus/common/model"
	"github.com/prometheus/prometheus/model/histogram"
	"github.com/prometheus/prometheus/model/labels"
	"github.com/prometheus/prometheus/model/metadata"
	"go.opentelemetry.io/collector/pdata/pcommon"
	"go.opentelemetry.io/collector/pdata/pmetric"
)

var shardingBatchSizes = []int{200, 2000}

type shardingMode struct {
	name          string
	shardByLabels []string
}

var allShardingModes = []shardingMode{
	{name: "default"},
	{name: "job", shardByLabels: []string{"job"}},
	{name: "job_instance", shardByLabels: []string{"instance", "job"}},
}

type fleetConfig struct {
	numJobs                 int
	instsPerJob             int
	numShards               int
	countersPerTarget       int
	gaugesPerTarget         int
	nhcbHistPerTarget       int
	classicHistogramBuckets int
	nativeHistPerTarget     int
	exemplarRatio           float64
}

// defaultShardingFleet models a 400-target Kubernetes fleet (20 jobs x 20
// instances, 101 NHCB series per target including the standard Prometheus `up`
// gauge = 40,400 semantic series) sharded across 20 remote-write shards. Both
// 101 (NHCB) and 191 (expanded classic) are prime and coprime to 20 shards,
// preventing modular aliasing where HeadSeriesRef % numShards would repeatedly
// land on the same metric family across every target.
var defaultShardingFleet = fleetConfig{
	numJobs:                 20,
	instsPerJob:             20,
	numShards:               20,
	countersPerTarget:       40,
	gaugesPerTarget:         40,
	nhcbHistPerTarget:       10,
	classicHistogramBuckets: 8,
	nativeHistPerTarget:     10,
	exemplarRatio:           0.5,
}

func (c fleetConfig) nhcbSeriesPerTarget() int {
	return 1 + c.countersPerTarget + c.gaugesPerTarget + c.nhcbHistPerTarget + c.nativeHistPerTarget
}

func (c fleetConfig) classicSeriesPerTarget() int {
	return 1 + c.countersPerTarget + c.gaugesPerTarget + c.nhcbHistPerTarget*(c.classicHistogramBuckets+2) + c.nativeHistPerTarget
}

func (c fleetConfig) totalNHCBSeries() int {
	return c.numJobs * c.instsPerJob * c.nhcbSeriesPerTarget()
}

type shardedSeries struct {
	ref uint64
	ts  timeSeries
}

type targetCoord struct {
	jobIdx  int
	instIdx int
}

var workloadTypes = [...]string{"deployment", "statefulset", "daemonset", "cronjob"}

func targetResourceLabels(j, inst int) []string {
	job := fmt.Sprintf("kube-service-%02d", j)
	return []string{
		"cluster", "prod-us-central1-a",
		"instance", fmt.Sprintf("10.244.%d.%d:9090", j, inst),
		"job", job,
		"namespace", fmt.Sprintf("prod-namespace-%02d", j),
		"pod", fmt.Sprintf("%s-7f8b9c-%02d", job, inst),
		"team", fmt.Sprintf("platform-team-%02d", j%4),
		"workload_controller", fmt.Sprintf("%s-ctrl", job),
		"workload_type", workloadTypes[j%len(workloadTypes)],
	}
}

func fleetSeriesLabels(mName string, resKV []string, sIdx int, extra ...string) labels.Labels {
	kv := make([]string, 0, len(resKV)+6+len(extra))
	kv = append(kv, labels.MetricName, mName)
	kv = append(kv, resKV...)
	kv = append(kv,
		"reason", fmt.Sprintf("status_%d", sIdx%5),
		"remote", fmt.Sprintf("backend_peer_%02d", (sIdx/5)%4),
	)
	kv = append(kv, extra...)
	return labels.FromStrings(kv...)
}

// deterministicTraceID returns a deterministic 16-byte W3C trace ID and its
// 32-char lowercase hex encoding for a given scrape cycle and series ID.
func deterministicTraceID(cycle int, seriesID uint64) ([16]byte, string) {
	var raw [16]byte
	// Mix cycle and seriesID with splitmix64 constants so bytes have realistic
	// high entropy without relying on crypto/rand.
	x := (uint64(cycle+1) * 0x9e3779b97f4a7c15) ^ (seriesID * 0xbf58476d1ce4e5b9)
	x = (x ^ (x >> 30)) * 0xbf58476d1ce4e5b9
	x = (x ^ (x >> 27)) * 0x94d049bb133111eb
	binary.BigEndian.PutUint64(raw[0:8], x^(x>>31))

	y := (seriesID * 0x9e3779b97f4a7c15) ^ (uint64(cycle+17) * 0x94d049bb133111eb)
	y = (y ^ (y >> 30)) * 0xbf58476d1ce4e5b9
	y = (y ^ (y >> 27)) * 0x94d049bb133111eb
	binary.BigEndian.PutUint64(raw[8:16], y^(y>>31))

	return raw, hex.EncodeToString(raw[:])
}

func shuffledTargets(cfg fleetConfig) []targetCoord {
	targets := make([]targetCoord, 0, cfg.numJobs*cfg.instsPerJob)
	for j := range cfg.numJobs {
		for inst := range cfg.instsPerJob {
			targets = append(targets, targetCoord{jobIdx: j, instIdx: inst})
		}
	}
	// Shuffle target arrival order deterministically to model staggered scrapes
	// across targets while keeping each target's scrape burst contiguous.
	rng := rand.New(rand.NewPCG(42, 20687))
	rng.Shuffle(len(targets), func(i, j int) {
		targets[i], targets[j] = targets[j], targets[i]
	})
	return targets
}

// generateFleetCycle builds one scrape cycle of the fleet in both NHCB form
// (used by RW2+nhcb, RW2+nhcb-help, OTLP, and OTAP) and expanded classic
// histogram form (used by RW1 and classic RW2), carrying identical semantic data.
func generateFleetCycle(cfg fleetConfig, cycle int) (nhcbFleet []shardedSeries, classicFleet []shardedSeries) {
	targets := shuffledTargets(cfg)
	nhcbFleet = make([]shardedSeries, 0, cfg.totalNHCBSeries())
	classicFleet = make([]shardedSeries, 0, cfg.numJobs*cfg.instsPerJob*cfg.classicSeriesPerTarget())

	exemplarInterval := int(1 / cfg.exemplarRatio)
	baseTs := int64(1724844902198) + int64(cycle)*15_000
	createdTs := int64(1724837702198)

	// Pre-generate base native histograms deterministically once per call.
	baseNativeHists := histogram.GenerateBigTestHistograms(cfg.nativeHistPerTarget, 100)

	var nhcbRef, classicRef uint64
	for tIdx, tc := range targets {
		resKV := targetResourceLabels(tc.jobIdx, tc.instIdx)

		// Standard Prometheus target health gauge; keeps per-target series counts
		// prime (101 NHCB, 191 classic) so HeadSeriesRef % 20 never aliases to a
		// subset of metric families.
		upLbls := append([]string{labels.MetricName, "up"}, resKV...)
		upTs := timeSeries{
			seriesLabels: labels.FromStrings(upLbls...),
			value:        1,
			metadata:     &metadata.Metadata{Type: model.MetricTypeGauge, Help: help("up"), Unit: ""},
			timestamp:    baseTs,
		}
		nhcbRef++
		classicRef++
		nhcbFleet = append(nhcbFleet, shardedSeries{ref: nhcbRef, ts: upTs})
		classicFleet = append(classicFleet, shardedSeries{ref: classicRef, ts: upTs})

		for c := range cfg.countersPerTarget {
			mName := fmt.Sprintf("metric_my_own_counter_bytes%d_total", c/4)
			lbls := fleetSeriesLabels(mName, resKV, c%4)
			ts := timeSeries{
				seriesLabels:     lbls,
				value:            0.123093 + float64(tIdx*100+c) + float64(cycle)*3.5,
				metadata:         &metadata.Metadata{Type: model.MetricTypeCounter, Help: help(mName), Unit: "bytes"},
				timestamp:        baseTs,
				createdTimestamp: createdTs,
			}
			nhcbRef++
			classicRef++
			if int(nhcbRef)%exemplarInterval == 0 {
				_, hexID := deterministicTraceID(cycle, nhcbRef)
				ts.exemplarLabels = labels.FromStrings("trace_id", hexID)
			}
			nhcbFleet = append(nhcbFleet, shardedSeries{ref: nhcbRef, ts: ts})
			classicFleet = append(classicFleet, shardedSeries{ref: classicRef, ts: ts})
		}

		for g := range cfg.gaugesPerTarget {
			mName := fmt.Sprintf("metric_my_own_gauge_operations%d", g/4)
			lbls := fleetSeriesLabels(mName, resKV, g%4)
			ts := timeSeries{
				seriesLabels: lbls,
				value:        120412431 + float64(tIdx*100+g) + float64((cycle*7+g)%13-6),
				metadata:     &metadata.Metadata{Type: model.MetricTypeGauge, Help: help(mName), Unit: "operations"},
				timestamp:    baseTs,
			}
			nhcbRef++
			classicRef++
			if int(nhcbRef)%exemplarInterval == 0 {
				_, hexID := deterministicTraceID(cycle, nhcbRef)
				ts.exemplarLabels = labels.FromStrings("trace_id", hexID)
			}
			nhcbFleet = append(nhcbFleet, shardedSeries{ref: nhcbRef, ts: ts})
			classicFleet = append(classicFleet, shardedSeries{ref: classicRef, ts: ts})
		}

		for h := range cfg.nhcbHistPerTarget {
			mName := fmt.Sprintf("metric_my_own_classic_histogram_seconds%d", h/2)
			meta := &metadata.Metadata{Type: model.MetricTypeHistogram, Help: help(mName), Unit: "seconds"}
			sCombo := h % 2

			nhcbRef++
			var exLabels labels.Labels
			if int(nhcbRef)%exemplarInterval == 0 {
				_, hexID := deterministicTraceID(cycle, nhcbRef)
				exLabels = labels.FromStrings("trace_id", hexID)
			}

			bounds := make([]float64, cfg.classicHistogramBuckets)
			cumCounts := make([]uint64, cfg.classicHistogramBuckets)
			nhcbHist := &histogram.Histogram{
				Schema:        histogram.CustomBucketsSchema,
				CustomValues:  bounds,
				PositiveSpans: []histogram.Span{{Offset: 0, Length: uint32(cfg.classicHistogramBuckets)}},
			}
			var prevBucketCount int64
			var cum uint64
			for bIdx := range cfg.classicHistogramBuckets {
				bounds[bIdx] = float64(100230 + (h % 10) + bIdx*100)
				bucketCount := int64(110 + bIdx*10 + (tIdx+h)%7 + cycle*2)
				cum += uint64(bucketCount)
				cumCounts[bIdx] = cum
				nhcbHist.PositiveBuckets = append(nhcbHist.PositiveBuckets, bucketCount-prevBucketCount)
				prevBucketCount = bucketCount
			}
			nhcbHist.Count = cum
			nhcbHist.Sum = 121.2123 + float64(tIdx*10+h) + float64(cycle)*12.5
			nhcbHist.Compact(0)

			nhcbFleet = append(nhcbFleet, shardedSeries{
				ref: nhcbRef,
				ts: timeSeries{
					seriesLabels:     fleetSeriesLabels(mName, resKV, sCombo),
					histogram:        nhcbHist,
					metadata:         meta,
					timestamp:        baseTs,
					createdTimestamp: createdTs,
					exemplarLabels:   exLabels,
				},
			})

			// Expand the same histogram into classic _bucket, _sum, and _count series.
			for bIdx := range cfg.classicHistogramBuckets {
				classicRef++
				classicFleet = append(classicFleet, shardedSeries{
					ref: classicRef,
					ts: timeSeries{
						seriesLabels:     fleetSeriesLabels(mName+"_bucket", resKV, sCombo, "le", strconv.FormatFloat(bounds[bIdx], 'f', 1, 64)),
						value:            float64(cumCounts[bIdx]),
						metadata:         meta,
						timestamp:        baseTs,
						createdTimestamp: createdTs,
						exemplarLabels:   exLabels,
					},
				})
			}
			classicRef++
			classicFleet = append(classicFleet, shardedSeries{
				ref: classicRef,
				ts: timeSeries{
					seriesLabels:     fleetSeriesLabels(mName+"_sum", resKV, sCombo),
					value:            nhcbHist.Sum,
					metadata:         meta,
					timestamp:        baseTs,
					createdTimestamp: createdTs,
					exemplarLabels:   exLabels,
				},
			})
			classicRef++
			classicFleet = append(classicFleet, shardedSeries{
				ref: classicRef,
				ts: timeSeries{
					seriesLabels:     fleetSeriesLabels(mName+"_count", resKV, sCombo),
					value:            float64(nhcbHist.Count),
					metadata:         meta,
					timestamp:        baseTs,
					createdTimestamp: createdTs,
					exemplarLabels:   exLabels,
				},
			})
		}

		for n := range cfg.nativeHistPerTarget {
			mName := fmt.Sprintf("metric_my_own_native_histogram_seconds%d", n/2)
			lbls := fleetSeriesLabels(mName, resKV, n%2)
			histCopy := baseNativeHists[n].Copy()
			histCopy.Count += uint64(cycle) * 5
			histCopy.Sum += float64(cycle) * 4.25
			ts := timeSeries{
				seriesLabels:     lbls,
				metadata:         &metadata.Metadata{Type: model.MetricTypeHistogram, Help: help(mName), Unit: "seconds"},
				timestamp:        baseTs,
				createdTimestamp: createdTs,
				histogram:        histCopy,
			}
			nhcbRef++
			classicRef++
			if int(nhcbRef)%exemplarInterval == 0 {
				_, hexID := deterministicTraceID(cycle, nhcbRef)
				ts.exemplarLabels = labels.FromStrings("trace_id", hexID)
			}
			nhcbFleet = append(nhcbFleet, shardedSeries{ref: nhcbRef, ts: ts})
			classicFleet = append(classicFleet, shardedSeries{ref: classicRef, ts: ts})
		}
	}
	return nhcbFleet, classicFleet
}

type cachedFleetCycle struct {
	nhcb    []shardedSeries
	classic []shardedSeries
}

var (
	fleetCycleCacheMu sync.Mutex
	fleetCycleCache   = map[int]cachedFleetCycle{}
)

func getDefaultFleetCycle(cycle int) ([]shardedSeries, []shardedSeries) {
	fleetCycleCacheMu.Lock()
	defer fleetCycleCacheMu.Unlock()
	if c, ok := fleetCycleCache[cycle]; ok {
		return c.nhcb, c.classic
	}
	nhcb, classic := generateFleetCycle(defaultShardingFleet, cycle)
	fleetCycleCache[cycle] = cachedFleetCycle{nhcb: nhcb, classic: classic}
	return nhcb, classic
}

// shardGroup tracks bounded round-robin bucket assignment for one label-hash
// group, mirroring QueueManager.shardGroups in prometheus/prometheus#20687
// (commit af683a6fb).
type shardGroup struct {
	bucketID uint64
	count    int
}

// shardRouter mirrors QueueManager.StoreSeries + computeShardKey in
// prometheus/prometheus#20687: each unique series ref is assigned a shard key
// once and cached across scrape cycles. Groups sharing a configured label hash
// fill consecutive round-robin buckets capped at bucketSize (= max_samples_per_send)
// series so small targets stay pinned while large groups stripe evenly across
// all shards. Series lacking all configured labels fall back to ref.
type shardRouter struct {
	sortedLabels    []string
	bucketSize      int
	nextShardBucket uint64
	shardGroups     map[uint64]shardGroup
	seriesShardKeys map[uint64]uint64
	hashBuf         []byte
}

func newShardRouter(mode shardingMode, bucketSize int) *shardRouter {
	if len(mode.shardByLabels) == 0 {
		return &shardRouter{}
	}
	sorted := slices.Clone(mode.shardByLabels)
	slices.Sort(sorted)
	return &shardRouter{
		sortedLabels:    sorted,
		bucketSize:      bucketSize,
		shardGroups:     make(map[uint64]shardGroup),
		seriesShardKeys: make(map[uint64]uint64),
	}
}

func (r *shardRouter) shardKey(s shardedSeries) uint64 {
	if r.seriesShardKeys == nil {
		return s.ref
	}
	if sk, ok := r.seriesShardKeys[s.ref]; ok {
		return sk
	}
	var h uint64
	h, r.hashBuf = s.ts.seriesLabels.HashForLabels(r.hashBuf, r.sortedLabels...)
	if len(r.hashBuf) == 0 {
		r.seriesShardKeys[s.ref] = s.ref
		return s.ref
	}
	g, ok := r.shardGroups[h]
	if !ok || g.count >= r.bucketSize {
		g.bucketID = r.nextShardBucket
		r.nextShardBucket++
		g.count = 0
	}
	g.count++
	r.shardGroups[h] = g
	r.seriesShardKeys[s.ref] = g.bucketID
	return g.bucketID
}

type shardBatch struct {
	shardID int
	cycle   int
	series  []timeSeries
}

type shardingLocalityStats struct {
	activeShards   int
	maxShardSeries int
	totalBatches   int
	avgTargets     float64
	avgJobs        float64
}

// partitionFleetAcrossShards routes series onto numShards using mode's bounded
// round-robin striping, slices each shard into batchSize batches, and returns
// both per-shard batch streams and round-robin interleaved batches across shards.
func partitionFleetAcrossShards(
	fleet []shardedSeries,
	numShards int,
	batchSize int,
	mode shardingMode,
	cycle int,
) (perShard [][]shardBatch, interleaved []shardBatch, stats shardingLocalityStats) {
	router := newShardRouter(mode, batchSize)

	buckets := make([][]timeSeries, numShards)
	for _, s := range fleet {
		idx := int(router.shardKey(s) % uint64(numShards))
		buckets[idx] = append(buckets[idx], s.ts)
	}

	perShard = make([][]shardBatch, numShards)
	var totalTargets, totalJobs, maxBatches int
	for shardID, bucket := range buckets {
		if len(bucket) == 0 {
			continue
		}
		stats.activeShards++
		if len(bucket) > stats.maxShardSeries {
			stats.maxShardSeries = len(bucket)
		}
		for start := 0; start < len(bucket); start += batchSize {
			end := min(start+batchSize, len(bucket))
			b := shardBatch{shardID: shardID, cycle: cycle, series: bucket[start:end]}
			perShard[shardID] = append(perShard[shardID], b)

			targets := make(map[string]struct{})
			jobs := make(map[string]struct{})
			for _, ts := range b.series {
				job := ts.seriesLabels.Get("job")
				targets[job+"|"+ts.seriesLabels.Get("instance")] = struct{}{}
				jobs[job] = struct{}{}
			}
			totalTargets += len(targets)
			totalJobs += len(jobs)
			stats.totalBatches++
		}
		if len(perShard[shardID]) > maxBatches {
			maxBatches = len(perShard[shardID])
		}
	}

	interleaved = make([]shardBatch, 0, stats.totalBatches)
	for bIdx := range maxBatches {
		for shardID := range numShards {
			if bIdx < len(perShard[shardID]) {
				interleaved = append(interleaved, perShard[shardID][bIdx])
			}
		}
	}
	if stats.totalBatches > 0 {
		stats.avgTargets = float64(totalTargets) / float64(stats.totalBatches)
		stats.avgJobs = float64(totalJobs) / float64(stats.totalBatches)
	}
	return perShard, interleaved, stats
}

type shardStreamPlan struct {
	numShards    int
	batchSize    int
	activeShards []int
	// warmupPerShard holds initial full batches per shard used to establish
	// stateful OTAP schemas and dictionaries before steady-state measurement.
	warmupPerShard [][]shardBatch
	// steadyPerShard holds measured full batches per shard.
	steadyPerShard [][]shardBatch
	// steadyInterleaved interleaves steady-state batches round-robin across
	// active shards so any prefix of benchmark iterations samples all shards.
	steadyInterleaved []shardBatch
	stats             shardingLocalityStats
	// semanticRatio converts raw series count to semantic (NHCB) series count
	// (1.0 for NHCB fleet; nhcbPerTarget/classicPerTarget for classic fleet).
	semanticRatio float64
}

// buildShardedStreams simulates continuous per-shard batching across multiple
// scrape cycles using prometheus/prometheus#20687's bounded round-robin
// striping so every emitted batch has exactly batchSize series and every active
// shard has both warmup batches and steady-state batches for stateful OTAP.
func buildShardedStreams(
	cfg fleetConfig,
	batchSize int,
	mode shardingMode,
	classic bool,
) shardStreamPlan {
	// Use enough cycles so every active shard emits at least one warmup batch
	// (containing >= 1,000 samples / >= 500 exemplars to settle OTAP schemas)
	// plus multiple steady-state batches.
	numCycles := 2
	warmupBatchesPerShard := 6
	if batchSize >= 2000 {
		numCycles = 6
		warmupBatchesPerShard = 1
	}

	router := newShardRouter(mode, batchSize)

	shardBufs := make([][]timeSeries, cfg.numShards)
	allPerShard := make([][]shardBatch, cfg.numShards)
	cycle0Counts := make([]int, cfg.numShards)

	for cycle := range numCycles {
		var nhcbFleet, classicFleet []shardedSeries
		if cfg == defaultShardingFleet {
			nhcbFleet, classicFleet = getDefaultFleetCycle(cycle)
		} else {
			nhcbFleet, classicFleet = generateFleetCycle(cfg, cycle)
		}
		fleet := nhcbFleet
		if classic {
			fleet = classicFleet
		}
		for _, s := range fleet {
			idx := int(router.shardKey(s) % uint64(cfg.numShards))
			if cycle == 0 {
				cycle0Counts[idx]++
			}
			shardBufs[idx] = append(shardBufs[idx], s.ts)
			if len(shardBufs[idx]) == batchSize {
				batchCopy := make([]timeSeries, batchSize)
				copy(batchCopy, shardBufs[idx])
				allPerShard[idx] = append(allPerShard[idx], shardBatch{
					shardID: idx,
					cycle:   cycle,
					series:  batchCopy,
				})
				shardBufs[idx] = shardBufs[idx][:0]
			}
		}
	}

	plan := shardStreamPlan{
		numShards:      cfg.numShards,
		batchSize:      batchSize,
		warmupPerShard: make([][]shardBatch, cfg.numShards),
		steadyPerShard: make([][]shardBatch, cfg.numShards),
		semanticRatio:  1.0,
	}
	if classic {
		plan.semanticRatio = float64(cfg.nhcbSeriesPerTarget()) / float64(cfg.classicSeriesPerTarget())
	}
	for _, n := range cycle0Counts {
		if n > plan.stats.maxShardSeries {
			plan.stats.maxShardSeries = n
		}
	}

	var totalTargets, totalJobs, maxSteady int
	for shardID, batches := range allPerShard {
		if len(batches) == 0 {
			continue
		}
		plan.activeShards = append(plan.activeShards, shardID)
		plan.stats.activeShards++

		warm := min(warmupBatchesPerShard, len(batches)-1)
		if warm < 1 && len(batches) >= 2 {
			warm = 1
		}
		plan.warmupPerShard[shardID] = batches[:warm]
		steady := batches[warm:]
		// Cap per-shard steady batches so benchmark setup stays fast while still
		// covering every active shard across multiple batches.
		maxSteadyPerShard := 3
		if batchSize >= 2000 {
			maxSteadyPerShard = 2
		}
		if len(steady) > maxSteadyPerShard {
			steady = steady[:maxSteadyPerShard]
		}
		plan.steadyPerShard[shardID] = steady
		if len(steady) > maxSteady {
			maxSteady = len(steady)
		}

		for _, b := range steady {
			targets := make(map[string]struct{})
			jobs := make(map[string]struct{})
			for _, ts := range b.series {
				job := ts.seriesLabels.Get("job")
				targets[job+"|"+ts.seriesLabels.Get("instance")] = struct{}{}
				jobs[job] = struct{}{}
			}
			totalTargets += len(targets)
			totalJobs += len(jobs)
			plan.stats.totalBatches++
		}
	}

	plan.steadyInterleaved = make([]shardBatch, 0, plan.stats.totalBatches)
	for bIdx := range maxSteady {
		for _, shardID := range plan.activeShards {
			if bIdx < len(plan.steadyPerShard[shardID]) {
				plan.steadyInterleaved = append(plan.steadyInterleaved, plan.steadyPerShard[shardID][bIdx])
			}
		}
	}
	if plan.stats.totalBatches > 0 {
		plan.stats.avgTargets = float64(totalTargets) / float64(plan.stats.totalBatches)
		plan.stats.avgJobs = float64(totalJobs) / float64(plan.stats.totalBatches)
	}
	return plan
}

func decodeHexTraceID(s string) []byte {
	raw, err := hex.DecodeString(s)
	if err == nil && len(raw) == 16 {
		return raw
	}
	return []byte(s)
}

// toOTLPBinaryTraceID converts a batch to OTLP protobuf with spec-compliant
// 16-byte TraceId fields so OTLP and OTAP carry identical trace ID bytes.
func toOTLPBinaryTraceID(batch []timeSeries) *colmetricsv1.ExportMetricsServiceRequest {
	req := toOTLP(batch)
	for _, rm := range req.ResourceMetrics {
		for _, sm := range rm.ScopeMetrics {
			for _, m := range sm.Metrics {
				switch d := m.Data.(type) {
				case *metricsv1.Metric_Sum:
					for _, dp := range d.Sum.DataPoints {
						for _, ex := range dp.Exemplars {
							ex.TraceId = decodeHexTraceID(string(ex.TraceId))
						}
					}
				case *metricsv1.Metric_Gauge:
					for _, dp := range d.Gauge.DataPoints {
						for _, ex := range dp.Exemplars {
							ex.TraceId = decodeHexTraceID(string(ex.TraceId))
						}
					}
				case *metricsv1.Metric_Histogram:
					for _, dp := range d.Histogram.DataPoints {
						for _, ex := range dp.Exemplars {
							ex.TraceId = decodeHexTraceID(string(ex.TraceId))
						}
					}
				case *metricsv1.Metric_ExponentialHistogram:
					for _, dp := range d.ExponentialHistogram.DataPoints {
						for _, ex := range dp.Exemplars {
							ex.TraceId = decodeHexTraceID(string(ex.TraceId))
						}
					}
				}
			}
		}
	}
	return req
}

// toPmetric converts a batch into pmetric.Metrics with the exact same resource
// grouping, metric structure, and 16-byte trace IDs as toOTLPBinaryTraceID.
func toPmetric(batch []timeSeries) pmetric.Metrics {
	type resEntry struct {
		sm            pmetric.ScopeMetrics
		metricsByName map[string]pmetric.Metric
	}

	md := pmetric.NewMetrics()
	resourcesByHash := map[uint64]*resEntry{}
	var resBuilder labels.ScratchBuilder

	for _, ts := range batch {
		var (
			metricName string
			pointKVs   []labels.Label
		)
		resBuilder.Reset()
		ts.seriesLabels.Range(func(l labels.Label) {
			if l.Name == labels.MetricName {
				metricName = l.Value
				return
			}
			if isResourceLabel(l.Name) {
				resBuilder.Add(l.Name, l.Value)
				return
			}
			pointKVs = append(pointKVs, l)
		})
		resLabels := resBuilder.Labels()
		resHash := resLabels.Hash()

		re, ok := resourcesByHash[resHash]
		if !ok {
			rm := md.ResourceMetrics().AppendEmpty()
			resAttrs := rm.Resource().Attributes()
			resLabels.Range(func(l labels.Label) {
				resAttrs.PutStr(l.Name, l.Value)
			})
			sm := rm.ScopeMetrics().AppendEmpty()
			re = &resEntry{
				sm:            sm,
				metricsByName: map[string]pmetric.Metric{},
			}
			resourcesByHash[resHash] = re
		}

		m, ok := re.metricsByName[metricName]
		if !ok {
			m = re.sm.Metrics().AppendEmpty()
			m.SetName(metricName)
			m.SetDescription(ts.metadata.Help)
			m.SetUnit(ts.metadata.Unit)
			switch ts.metadata.Type {
			case model.MetricTypeCounter:
				sum := m.SetEmptySum()
				sum.SetAggregationTemporality(pmetric.AggregationTemporalityCumulative)
				sum.SetIsMonotonic(true)
			case model.MetricTypeGauge:
				m.SetEmptyGauge()
			case model.MetricTypeHistogram:
				if ts.histogram != nil && histogram.IsCustomBucketsSchema(ts.histogram.Schema) {
					h := m.SetEmptyHistogram()
					h.SetAggregationTemporality(pmetric.AggregationTemporalityCumulative)
				} else {
					eh := m.SetEmptyExponentialHistogram()
					eh.SetAggregationTemporality(pmetric.AggregationTemporalityCumulative)
				}
			default:
				panic(fmt.Sprintf("unsupported metric type: %v", ts.metadata.Type))
			}
			re.metricsByName[metricName] = m
		}

		timeNano := pcommon.Timestamp(uint64(ts.timestamp) * 1e6)
		startTimeNano := pcommon.Timestamp(uint64(ts.createdTimestamp) * 1e6)

		appendExemplar := func(exs pmetric.ExemplarSlice) {
			if len(ts.exemplarLabels) == 0 {
				return
			}
			ex := exs.AppendEmpty()
			ex.SetTimestamp(timeNano)
			ex.SetDoubleValue(12414)
			ts.exemplarLabels.Range(func(l labels.Label) {
				if l.Name == "trace_id" {
					raw := decodeHexTraceID(l.Value)
					if len(raw) == 16 {
						var tid pcommon.TraceID
						copy(tid[:], raw)
						ex.SetTraceID(tid)
					}
					return
				}
				ex.FilteredAttributes().PutStr(l.Name, l.Value)
			})
		}

		putAttrs := func(dst pcommon.Map) {
			for _, l := range pointKVs {
				dst.PutStr(l.Name, l.Value)
			}
		}

		switch m.Type() {
		case pmetric.MetricTypeSum:
			dp := m.Sum().DataPoints().AppendEmpty()
			putAttrs(dp.Attributes())
			dp.SetStartTimestamp(startTimeNano)
			dp.SetTimestamp(timeNano)
			dp.SetDoubleValue(ts.value)
			appendExemplar(dp.Exemplars())
		case pmetric.MetricTypeGauge:
			dp := m.Gauge().DataPoints().AppendEmpty()
			putAttrs(dp.Attributes())
			dp.SetTimestamp(timeNano)
			dp.SetDoubleValue(ts.value)
			appendExemplar(dp.Exemplars())
		case pmetric.MetricTypeHistogram:
			dp := m.Histogram().DataPoints().AppendEmpty()
			putAttrs(dp.Attributes())
			dp.SetStartTimestamp(startTimeNano)
			dp.SetTimestamp(timeNano)
			dp.SetCount(ts.histogram.Count)
			dp.SetSum(ts.histogram.Sum)
			dp.ExplicitBounds().FromRaw(ts.histogram.CustomValues)
			dp.BucketCounts().FromRaw(customBucketsToOTLPBucketCounts(ts.histogram))
			appendExemplar(dp.Exemplars())
		case pmetric.MetricTypeExponentialHistogram:
			dp := m.ExponentialHistogram().DataPoints().AppendEmpty()
			putAttrs(dp.Attributes())
			dp.SetStartTimestamp(startTimeNano)
			dp.SetTimestamp(timeNano)
			dp.SetCount(ts.histogram.Count)
			dp.SetSum(ts.histogram.Sum)
			dp.SetScale(ts.histogram.Schema)
			dp.SetZeroCount(ts.histogram.ZeroCount)
			dp.SetZeroThreshold(ts.histogram.ZeroThreshold)
			if pos := spansAndDeltasToOTLPBuckets(ts.histogram.PositiveSpans, ts.histogram.PositiveBuckets); pos != nil {
				dp.Positive().SetOffset(pos.Offset)
				dp.Positive().BucketCounts().FromRaw(pos.BucketCounts)
			}
			if neg := spansAndDeltasToOTLPBuckets(ts.histogram.NegativeSpans, ts.histogram.NegativeBuckets); neg != nil {
				dp.Negative().SetOffset(neg.Offset)
				dp.Negative().BucketCounts().FromRaw(neg.BucketCounts)
			}
			appendExemplar(dp.Exemplars())
		}
	}

	return md
}

func TestShardingFleetLocality(t *testing.T) {
	nhcbFleet, classicFleet := generateFleetCycle(defaultShardingFleet, 0)
	testutil.Equals(t, defaultShardingFleet.totalNHCBSeries(), len(nhcbFleet))
	testutil.Equals(t, defaultShardingFleet.numJobs*defaultShardingFleet.instsPerJob*defaultShardingFleet.classicSeriesPerTarget(), len(classicFleet))

	// Verify NHCB histograms validate cleanly and label sharding improves locality.
	for _, s := range nhcbFleet {
		if s.ts.histogram != nil {
			testutil.Ok(t, s.ts.histogram.Validate())
		}
	}

	_, defBatches, defStats := partitionFleetAcrossShards(nhcbFleet, defaultShardingFleet.numShards, 2000, allShardingModes[0], 0)
	_, _, jobStats := partitionFleetAcrossShards(nhcbFleet, defaultShardingFleet.numShards, 2000, allShardingModes[1], 0)
	_, _, jiStats := partitionFleetAcrossShards(nhcbFleet, defaultShardingFleet.numShards, 2000, allShardingModes[2], 0)

	t.Logf("batch=2000 default: shards=%d batches=%d targets/batch=%.1f jobs/batch=%.1f", defStats.activeShards, defStats.totalBatches, defStats.avgTargets, defStats.avgJobs)
	t.Logf("batch=2000 job:     shards=%d batches=%d targets/batch=%.1f jobs/batch=%.1f", jobStats.activeShards, jobStats.totalBatches, jobStats.avgTargets, jobStats.avgJobs)
	t.Logf("batch=2000 job_ins: shards=%d batches=%d targets/batch=%.1f jobs/batch=%.1f", jiStats.activeShards, jiStats.totalBatches, jiStats.avgTargets, jiStats.avgJobs)

	testutil.Assert(t, jobStats.avgTargets < defStats.avgTargets/5, "job sharding should dramatically cut targets/batch")
	testutil.Assert(t, jiStats.avgTargets < defStats.avgTargets/5, "job_instance sharding should dramatically cut targets/batch")
	testutil.Assert(t, jobStats.avgJobs < defStats.avgJobs/5, "job sharding should dramatically cut jobs/batch")

	// Verify pmetric conversion preserves total data points.
	pm := toPmetric(defBatches[0].series)
	testutil.Equals(t, len(defBatches[0].series), pm.DataPointCount())

	// Verify no modular aliasing under default sharding: a 200-series batch must
	// contain nearly all 31 metric families, just like job and job_instance.
	for _, batchSize := range shardingBatchSizes {
		for _, mode := range allShardingModes {
			plan := buildShardedStreams(defaultShardingFleet, batchSize, mode, false)
			var totalNames int
			for _, sb := range plan.steadyInterleaved {
				names := map[string]struct{}{}
				for _, ts := range sb.series {
					names[ts.seriesLabels.Get(labels.MetricName)] = struct{}{}
				}
				totalNames += len(names)
			}
			avgNames := float64(totalNames) / float64(len(plan.steadyInterleaved))
			t.Logf("batch=%d sharding=%-12s activeShards=%d maxShardSeries=%d steadyBatches=%d targets/batch=%.1f jobs/batch=%.1f metrics/batch=%.1f",
				batchSize, mode.name, plan.stats.activeShards, plan.stats.maxShardSeries, len(plan.steadyInterleaved), plan.stats.avgTargets, plan.stats.avgJobs, avgNames)
			testutil.Assert(t, avgNames >= 28.0, fmt.Sprintf("expected >=28 metric families per batch for batch=%d sharding=%s, got %.1f", batchSize, mode.name, avgNames))
			// Bounded round-robin striping activates all 20 shards across every mode.
			testutil.Equals(t, defaultShardingFleet.numShards, plan.stats.activeShards)
		}
	}
}
