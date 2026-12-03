// Copyright (c) Bartłomiej Płotka @bwplotka
// Licensed under the Apache License 2.0.

package metricsstreaming

import (
	"bytes"
	"context"
	"crypto/tls"
	"encoding/binary"
	"fmt"
	"io"
	"net"
	"net/http"
	"sync"
	"testing"

	colmetricsv1 "github.com/bwplotka/benchmarks/benchmarks/metrics-streaming/io/opentelemetry/proto/collector/metrics/v1"
	prompb "github.com/bwplotka/benchmarks/benchmarks/metrics-streaming/io/prometheus/write/v1"
	writev2 "github.com/bwplotka/benchmarks/benchmarks/metrics-streaming/io/prometheus/write/v2"
	"github.com/efficientgo/core/testutil"
	"github.com/klauspost/compress/gzip"
	"github.com/klauspost/compress/zstd"
	colarspb "github.com/open-telemetry/otel-arrow/go/api/experimental/arrow/v1"
	arrowcfg "github.com/open-telemetry/otel-arrow/go/pkg/config"
	"github.com/open-telemetry/otel-arrow/go/pkg/otel/arrow_record"
	"go.opentelemetry.io/collector/pdata/pcommon"
	"go.opentelemetry.io/collector/pdata/pmetric"
	"golang.org/x/net/http2"
	"golang.org/x/net/http2/h2c"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/protobuf/proto"
)

type preparedShardingData struct {
	nhcbPlan         shardStreamPlan
	classicPlan      shardStreamPlan
	v1Msgs           []vtprotobufEnhancedMessage
	v2ClassicMsgs    []vtprotobufEnhancedMessage
	v2NHCBMsgs       []vtprotobufEnhancedMessage
	v2NoHelpMsgs     []vtprotobufEnhancedMessage
	otlpMsgs         []*colmetricsv1.ExportMetricsServiceRequest
	otlpVTMsgs       []vtprotobufEnhancedMessage
	pmetrics         []pmetric.Metrics
	warmupPmetrics   [][]pmetric.Metrics
	avgV2ClassicSym  float64
	avgV2NHCBSym     float64
	avgV2NoHelpSym   float64
	avgOTLPResources float64
}

var (
	shardingDataCacheMu sync.Mutex
	shardingDataCache   = map[string]*preparedShardingData{}
)

// getPreparedShardingData builds and caches immutable protocol messages for a
// (batchSize, shardingMode) pair so repeated -count runs do not rebuild the
// 40k-series fleet on every iteration.
func getPreparedShardingData(batchSize int, mode shardingMode) *preparedShardingData {
	key := fmt.Sprintf("%d/%s", batchSize, mode.name)
	shardingDataCacheMu.Lock()
	defer shardingDataCacheMu.Unlock()
	if d, ok := shardingDataCache[key]; ok {
		return d
	}

	nhcbPlan := buildShardedStreams(defaultShardingFleet, batchSize, mode, false)
	classicPlan := buildShardedStreams(defaultShardingFleet, batchSize, mode, true)

	d := &preparedShardingData{
		nhcbPlan:       nhcbPlan,
		classicPlan:    classicPlan,
		v1Msgs:         make([]vtprotobufEnhancedMessage, len(classicPlan.steadyInterleaved)),
		v2ClassicMsgs:  make([]vtprotobufEnhancedMessage, len(classicPlan.steadyInterleaved)),
		v2NHCBMsgs:     make([]vtprotobufEnhancedMessage, len(nhcbPlan.steadyInterleaved)),
		v2NoHelpMsgs:   make([]vtprotobufEnhancedMessage, len(nhcbPlan.steadyInterleaved)),
		otlpMsgs:       make([]*colmetricsv1.ExportMetricsServiceRequest, len(nhcbPlan.steadyInterleaved)),
		otlpVTMsgs:     make([]vtprotobufEnhancedMessage, len(nhcbPlan.steadyInterleaved)),
		pmetrics:       make([]pmetric.Metrics, len(nhcbPlan.steadyInterleaved)),
		warmupPmetrics: make([][]pmetric.Metrics, nhcbPlan.numShards),
	}

	var v2ClassicSymbols int
	for i, sb := range classicPlan.steadyInterleaved {
		d.v1Msgs[i] = toV1(sb.series, true, true)
		v2 := toV2(sb.series, true)
		d.v2ClassicMsgs[i] = v2
		v2ClassicSymbols += len(v2.Symbols)
	}

	var v2NHCBSymbols, v2NoHelpSymbols, otlpResources int
	for i, sb := range nhcbPlan.steadyInterleaved {
		v2 := toV2(sb.series, true)
		d.v2NHCBMsgs[i] = v2
		v2NHCBSymbols += len(v2.Symbols)

		v2nh := toV2(sb.series, false)
		d.v2NoHelpMsgs[i] = v2nh
		v2NoHelpSymbols += len(v2nh.Symbols)

		otlp := toOTLPBinaryTraceID(sb.series)
		d.otlpMsgs[i] = otlp
		d.otlpVTMsgs[i] = otlp
		otlpResources += len(otlp.ResourceMetrics)

		d.pmetrics[i] = toPmetric(sb.series)
	}

	for _, shardID := range nhcbPlan.activeShards {
		for _, wb := range nhcbPlan.warmupPerShard[shardID] {
			d.warmupPmetrics[shardID] = append(d.warmupPmetrics[shardID], toPmetric(wb.series))
		}
	}

	d.avgV2ClassicSym = float64(v2ClassicSymbols) / float64(len(d.v2ClassicMsgs))
	d.avgV2NHCBSym = float64(v2NHCBSymbols) / float64(len(d.v2NHCBMsgs))
	d.avgV2NoHelpSym = float64(v2NoHelpSymbols) / float64(len(d.v2NoHelpMsgs))
	d.avgOTLPResources = float64(otlpResources) / float64(len(d.otlpMsgs))

	shardingDataCache[key] = d
	return d
}

func clonePmetrics(src []pmetric.Metrics) []pmetric.Metrics {
	dst := make([]pmetric.Metrics, len(src))
	for i, pm := range src {
		cp := pmetric.NewMetrics()
		pm.CopyTo(cp)
		dst[i] = cp
	}
	return dst
}

// rotatePmetricTraceIDs advances exemplar trace IDs by a deterministic pass
// nonce so multi-pass OTAP streaming benchmarks do not get artificial dictionary
// hits on identical trace IDs from an earlier pass.
func rotatePmetricTraceIDs(pms []pmetric.Metrics, pass uint64) {
	var nonce [16]byte
	binary.BigEndian.PutUint64(nonce[0:8], pass*0x9e3779b97f4a7c15)
	binary.BigEndian.PutUint64(nonce[8:16], pass*0xbf58476d1ce4e5b9)

	mutateExemplars := func(exs pmetric.ExemplarSlice) {
		for i := range exs.Len() {
			ex := exs.At(i)
			tid := ex.TraceID()
			if tid.IsEmpty() {
				continue
			}
			var next pcommon.TraceID
			for k := range 16 {
				next[k] = tid[k] ^ nonce[k]
			}
			ex.SetTraceID(next)
		}
	}

	for _, pm := range pms {
		rms := pm.ResourceMetrics()
		for r := range rms.Len() {
			sms := rms.At(r).ScopeMetrics()
			for s := range sms.Len() {
				ms := sms.At(s).Metrics()
				for m := range ms.Len() {
					metric := ms.At(m)
					switch metric.Type() {
					case pmetric.MetricTypeSum:
						dps := metric.Sum().DataPoints()
						for j := range dps.Len() {
							mutateExemplars(dps.At(j).Exemplars())
						}
					case pmetric.MetricTypeGauge:
						dps := metric.Gauge().DataPoints()
						for j := range dps.Len() {
							mutateExemplars(dps.At(j).Exemplars())
						}
					case pmetric.MetricTypeHistogram:
						dps := metric.Histogram().DataPoints()
						for j := range dps.Len() {
							mutateExemplars(dps.At(j).Exemplars())
						}
					case pmetric.MetricTypeExponentialHistogram:
						dps := metric.ExponentialHistogram().DataPoints()
						for j := range dps.Len() {
							mutateExemplars(dps.At(j).Exemplars())
						}
					}
				}
			}
		}
	}
}

// otapProducerOptions selects Arrow IPC compression for OTAP. For zstd we match
// the standard OTel Arrow configuration (Arrow IPC Zstd plus transport Zstd);
// for none, snappy, and gzip we disable IPC Zstd so transport compression is
// compared cleanly without double-compressing.
func otapProducerOptions(compr Compression) []arrowcfg.Option {
	if compr == CompressionZstd {
		return []arrowcfg.Option{arrowcfg.WithZstd()}
	}
	return []arrowcfg.Option{arrowcfg.WithNoZstd()}
}

func newOTAPProducer(tb testing.TB, compr Compression) *arrow_record.Producer {
	tb.Helper()
	p := arrow_record.NewProducerWithOptions(otapProducerOptions(compr)...)
	tb.Cleanup(func() { _ = p.Close() })
	return p
}

// Recommended CLI invocation:
//
//	export bench=bench-sharding-encode-12-2026 && go test \
//	    -run '^$' -bench '^BenchmarkShardingEncode' \
//	    -benchtime 200ms -count 6 -cpu 2 -timeout 999m -benchmem \
//	| tee ${bench}.txt
func BenchmarkShardingEncode(b *testing.B) {
	benchmarkShardingEncode(testutil.NewTB(b))
}

func TestBenchmarkShardingEncode(t *testing.T) {
	benchmarkShardingEncode(testutil.NewTB(t))
}

func benchmarkShardingEncode(b testutil.TB) {
	b.Helper()

	for _, batchSize := range shardingBatchSizes {
		b.Run(fmt.Sprintf("batch=%d", batchSize), func(b testutil.TB) {
			for _, mode := range allShardingModes {
				b.Run(fmt.Sprintf("sharding=%s", mode.name), func(b testutil.TB) {
					data := getPreparedShardingData(batchSize, mode)

					for _, compr := range allCompressions {
						b.Run(fmt.Sprintf("compression=%s", compr), func(b testutil.TB) {
							b.Run("proto=prometheus.WriteRequest+experiments+metadata", func(b testutil.TB) {
								benchShardedProtoEncode(b, data.v1Msgs, data.classicPlan, compr, 0, 0)
							})
							b.Run("proto=io.prometheus.write.v2.Request", func(b testutil.TB) {
								benchShardedProtoEncode(b, data.v2ClassicMsgs, data.classicPlan, compr, data.avgV2ClassicSym, 0)
							})
							b.Run("proto=io.prometheus.write.v2.Request+nhcb", func(b testutil.TB) {
								benchShardedProtoEncode(b, data.v2NHCBMsgs, data.nhcbPlan, compr, data.avgV2NHCBSym, 0)
							})
							b.Run("proto=io.prometheus.write.v2.Request+nhcb-help", func(b testutil.TB) {
								benchShardedProtoEncode(b, data.v2NoHelpMsgs, data.nhcbPlan, compr, data.avgV2NoHelpSym, 0)
							})
							b.Run("proto=opentelemetry.proto.collector.metrics.v1.ExportMetricsServiceRequest", func(b testutil.TB) {
								benchShardedProtoEncode(b, data.otlpVTMsgs, data.nhcbPlan, compr, 0, data.avgOTLPResources)
							})
							b.Run("proto=otap-stream", func(b testutil.TB) {
								benchShardedOTAPStreamEncode(b, data, compr)
							})
							b.Run("proto=otap-unary", func(b testutil.TB) {
								benchShardedOTAPUnaryEncode(b, data, compr)
							})
						})
					}
				})
			}
		})
	}
}

func reportShardingMetrics(
	b testutil.TB,
	avgBytes float64,
	plan shardStreamPlan,
	avgSymbols float64,
	avgResources float64,
) {
	b.ReportMetric(avgBytes, "bytes/message")
	semanticPerBatch := float64(plan.batchSize) * plan.semanticRatio
	b.ReportMetric(avgBytes/semanticPerBatch, "bytes/semantic-series")
	b.ReportMetric(plan.stats.avgTargets, "targets/batch")
	b.ReportMetric(plan.stats.avgJobs, "jobs/batch")
	b.ReportMetric(float64(plan.stats.maxShardSeries), "max-shard-series")
	if avgSymbols > 0 {
		b.ReportMetric(avgSymbols, "symbols/batch")
	}
	if avgResources > 0 {
		b.ReportMetric(avgResources, "resources/batch")
	}
}

func benchShardedProtoEncode(
	b testutil.TB,
	msgs []vtprotobufEnhancedMessage,
	plan shardStreamPlan,
	compression Compression,
	avgSymbols float64,
	avgResources float64,
) {
	b.Helper()

	z, err := zstd.NewWriter(nil, zstd.WithEncoderLevel(zstd.SpeedFastest))
	testutil.Ok(b, err)
	b.Cleanup(func() { _ = z.Close() })
	gz, err := gzip.NewWriterLevel(nil, gzip.DefaultCompression)
	testutil.Ok(b, err)

	// Measure exact mean wire size across all steady-state batches once in setup
	// so bytes/message is deterministic regardless of b.N.
	var totalBytes int64
	for _, msg := range msgs {
		out, err := msg.MarshalVT()
		testutil.Ok(b, err)
		out = compressBytes(b, out, compression, z, gz)
		totalBytes += int64(len(out))
	}
	avgBytes := float64(totalBytes) / float64(len(msgs))

	b.ReportAllocs()
	b.ResetTimer()
	for i := range b.N() {
		msg := msgs[i%len(msgs)]
		out, err := msg.MarshalVT()
		testutil.Ok(b, err)
		out = compressBytes(b, out, compression, z, gz)
		if !b.IsBenchmark() && i == 0 {
			assertDecodability(b, out, msg, compression)
		}
	}
	reportShardingMetrics(b, avgBytes, plan, avgSymbols, avgResources)
}

func benchShardedOTAPStreamEncode(
	b testutil.TB,
	data *preparedShardingData,
	compression Compression,
) {
	b.Helper()

	plan := data.nhcbPlan
	z, err := zstd.NewWriter(nil, zstd.WithEncoderLevel(zstd.SpeedFastest))
	testutil.Ok(b, err)
	b.Cleanup(func() { _ = z.Close() })
	gz, err := gzip.NewWriterLevel(nil, gzip.DefaultCompression)
	testutil.Ok(b, err)

	producers := make([]*arrow_record.Producer, plan.numShards)
	for _, shardID := range plan.activeShards {
		p := newOTAPProducer(b, compression)
		for _, wm := range data.warmupPmetrics[shardID] {
			_, err := p.BatchArrowRecordsFromMetrics(wm)
			testutil.Ok(b, err)
		}
		producers[shardID] = p
	}

	// Measure steady-state wire size across one full pass with fresh trace IDs.
	var totalBytes int64
	for i, sb := range plan.steadyInterleaved {
		bar, err := producers[sb.shardID].BatchArrowRecordsFromMetrics(data.pmetrics[i])
		testutil.Ok(b, err)
		raw, err := proto.Marshal(bar)
		testutil.Ok(b, err)
		enc := compressBytes(b, raw, compression, z, gz)
		totalBytes += int64(len(enc))
	}
	avgBytes := float64(totalBytes) / float64(len(data.pmetrics))

	// Clone steady pmetrics and rotate trace IDs before each timed pass so
	// OTAP's dictionary does not get artificial hits on repeated trace IDs.
	timedPmetrics := clonePmetrics(data.pmetrics)
	var pass uint64 = 1
	rotatePmetricTraceIDs(timedPmetrics, pass)

	b.ReportAllocs()
	b.ResetTimer()
	for i := range b.N() {
		idx := i % len(timedPmetrics)
		if i > 0 && idx == 0 {
			b.StopTimer()
			pass++
			rotatePmetricTraceIDs(timedPmetrics, pass)
			b.StartTimer()
		}
		sb := plan.steadyInterleaved[idx]
		bar, err := producers[sb.shardID].BatchArrowRecordsFromMetrics(timedPmetrics[idx])
		testutil.Ok(b, err)
		raw, err := proto.Marshal(bar)
		testutil.Ok(b, err)
		_ = compressBytes(b, raw, compression, z, gz)
	}
	reportShardingMetrics(b, avgBytes, plan, 0, data.avgOTLPResources)
}

func benchShardedOTAPUnaryEncode(
	b testutil.TB,
	data *preparedShardingData,
	compression Compression,
) {
	b.Helper()

	plan := data.nhcbPlan
	z, err := zstd.NewWriter(nil, zstd.WithEncoderLevel(zstd.SpeedFastest))
	testutil.Ok(b, err)
	b.Cleanup(func() { _ = z.Close() })
	gz, err := gzip.NewWriterLevel(nil, gzip.DefaultCompression)
	testutil.Ok(b, err)

	opts := otapProducerOptions(compression)

	// Measure cold single-batch wire size across one batch per active shard.
	sampleN := min(len(plan.activeShards), len(data.pmetrics))
	var totalBytes int64
	for i := range sampleN {
		p := arrow_record.NewProducerWithOptions(opts...)
		bar, err := p.BatchArrowRecordsFromMetrics(data.pmetrics[i])
		testutil.Ok(b, err)
		raw, err := proto.Marshal(bar)
		testutil.Ok(b, err)
		enc := compressBytes(b, raw, compression, z, gz)
		totalBytes += int64(len(enc))
		testutil.Ok(b, p.Close())
	}
	avgBytes := float64(totalBytes) / float64(sampleN)

	b.ReportAllocs()
	b.ResetTimer()
	for i := range b.N() {
		pm := data.pmetrics[i%len(data.pmetrics)]
		p := arrow_record.NewProducerWithOptions(opts...)
		bar, err := p.BatchArrowRecordsFromMetrics(pm)
		testutil.Ok(b, err)
		raw, err := proto.Marshal(bar)
		testutil.Ok(b, err)
		_ = compressBytes(b, raw, compression, z, gz)
		testutil.Ok(b, p.Close())
	}
	reportShardingMetrics(b, avgBytes, plan, 0, data.avgOTLPResources)
}

// Recommended CLI invocation:
//
//	export bench=bench-sharding-decode-12-2026 && go test \
//	    -run '^$' -bench '^BenchmarkShardingDecode' \
//	    -benchtime 200ms -count 6 -cpu 2 -timeout 999m -benchmem \
//	| tee ${bench}.txt
func BenchmarkShardingDecode(b *testing.B) {
	benchmarkShardingDecode(testutil.NewTB(b))
}

func TestBenchmarkShardingDecode(t *testing.T) {
	benchmarkShardingDecode(testutil.NewTB(t))
}

func benchmarkShardingDecode(b testutil.TB) {
	b.Helper()

	for _, batchSize := range shardingBatchSizes {
		b.Run(fmt.Sprintf("batch=%d", batchSize), func(b testutil.TB) {
			for _, mode := range allShardingModes {
				b.Run(fmt.Sprintf("sharding=%s", mode.name), func(b testutil.TB) {
					data := getPreparedShardingData(batchSize, mode)

					for _, compr := range allCompressions {
						b.Run(fmt.Sprintf("compression=%s", compr), func(b testutil.TB) {
							b.Run("proto=prometheus.WriteRequest+experiments+metadata", func(b testutil.TB) {
								benchShardedProtoDecode(b, data.v1Msgs, data.classicPlan, func() vtprotobufEnhancedMessage {
									return &prompb.WriteRequest{}
								}, compr)
							})
							b.Run("proto=io.prometheus.write.v2.Request", func(b testutil.TB) {
								benchShardedProtoDecode(b, data.v2ClassicMsgs, data.classicPlan, func() vtprotobufEnhancedMessage {
									return &writev2.Request{}
								}, compr)
							})
							b.Run("proto=io.prometheus.write.v2.Request+nhcb", func(b testutil.TB) {
								benchShardedProtoDecode(b, data.v2NHCBMsgs, data.nhcbPlan, func() vtprotobufEnhancedMessage {
									return &writev2.Request{}
								}, compr)
							})
							b.Run("proto=io.prometheus.write.v2.Request+nhcb-help", func(b testutil.TB) {
								benchShardedProtoDecode(b, data.v2NoHelpMsgs, data.nhcbPlan, func() vtprotobufEnhancedMessage {
									return &writev2.Request{}
								}, compr)
							})
							b.Run("proto=opentelemetry.proto.collector.metrics.v1.ExportMetricsServiceRequest", func(b testutil.TB) {
								benchShardedProtoDecode(b, data.otlpVTMsgs, data.nhcbPlan, func() vtprotobufEnhancedMessage {
									return &colmetricsv1.ExportMetricsServiceRequest{}
								}, compr)
							})
							b.Run("proto=otap-stream", func(b testutil.TB) {
								benchShardedOTAPStreamDecode(b, data, compr)
							})
							b.Run("proto=otap-unary", func(b testutil.TB) {
								benchShardedOTAPUnaryDecode(b, data, compr)
							})
						})
					}
				})
			}
		})
	}
}

func benchShardedProtoDecode(
	b testutil.TB,
	msgs []vtprotobufEnhancedMessage,
	plan shardStreamPlan,
	newMsg func() vtprotobufEnhancedMessage,
	compression Compression,
) {
	b.Helper()

	encMsgs := make([][]byte, len(msgs))
	var totalBytes int64
	for i, msg := range msgs {
		enc := encodeMsg(b, msg, compression)
		encMsgs[i] = enc
		totalBytes += int64(len(enc))
	}
	avgBytes := float64(totalBytes) / float64(len(encMsgs))

	z, err := zstd.NewReader(nil)
	testutil.Ok(b, err)
	b.Cleanup(z.Close)
	var gz gzip.Reader

	b.ReportAllocs()
	b.ResetTimer()
	for i := range b.N() {
		decMsg := decompressBytes(b, encMsgs[i%len(encMsgs)], compression, z, &gz)
		out := newMsg()
		testutil.Ok(b, out.UnmarshalVT(decMsg))
	}
	reportShardingMetrics(b, avgBytes, plan, 0, 0)
}

func benchShardedOTAPStreamDecode(
	b testutil.TB,
	data *preparedShardingData,
	compression Compression,
) {
	b.Helper()

	plan := data.nhcbPlan
	zEnc, err := zstd.NewWriter(nil, zstd.WithEncoderLevel(zstd.SpeedFastest))
	testutil.Ok(b, err)
	b.Cleanup(func() { _ = zEnc.Close() })
	gzEnc, err := gzip.NewWriterLevel(nil, gzip.DefaultCompression)
	testutil.Ok(b, err)

	// Encode warmup and steady-state frames ONCE from fresh-trace-ID scrapes so
	// decoded wire frames match Encode and Transport byte-for-byte.
	warmupBars := make([][]*colarspb.BatchArrowRecords, plan.numShards)
	producers := make([]*arrow_record.Producer, plan.numShards)
	for _, shardID := range plan.activeShards {
		p := newOTAPProducer(b, compression)
		for _, wm := range data.warmupPmetrics[shardID] {
			bar, err := p.BatchArrowRecordsFromMetrics(wm)
			testutil.Ok(b, err)
			warmupBars[shardID] = append(warmupBars[shardID], bar)
		}
		producers[shardID] = p
	}

	encFrames := make([][]byte, len(data.pmetrics))
	var totalBytes int64
	for i, sb := range plan.steadyInterleaved {
		bar, err := producers[sb.shardID].BatchArrowRecordsFromMetrics(data.pmetrics[i])
		testutil.Ok(b, err)
		raw, err := proto.Marshal(bar)
		testutil.Ok(b, err)
		enc := compressBytes(b, raw, compression, zEnc, gzEnc)
		encFrames[i] = enc
		totalBytes += int64(len(enc))
	}
	avgBytes := float64(totalBytes) / float64(len(encFrames))

	consumers := make([]*arrow_record.Consumer, plan.numShards)
	resetConsumers := func() {
		for _, shardID := range plan.activeShards {
			if consumers[shardID] != nil {
				_ = consumers[shardID].Close()
			}
			c := arrow_record.NewConsumer()
			for _, wbar := range warmupBars[shardID] {
				_, err := c.MetricsFrom(wbar)
				testutil.Ok(b, err)
			}
			consumers[shardID] = c
		}
	}
	resetConsumers()
	b.Cleanup(func() {
		for _, c := range consumers {
			if c != nil {
				_ = c.Close()
			}
		}
	})

	zDec, err := zstd.NewReader(nil)
	testutil.Ok(b, err)
	b.Cleanup(zDec.Close)
	var gzDec gzip.Reader

	b.ReportAllocs()
	b.ResetTimer()
	for i := range b.N() {
		idx := i % len(encFrames)
		if i > 0 && idx == 0 {
			// Reset consumers back to post-warmup state before replaying the
			// delta-encoded steady frames so Arrow dictionary deltas stay in sync.
			b.StopTimer()
			resetConsumers()
			b.StartTimer()
		}
		sb := plan.steadyInterleaved[idx]
		dec := decompressBytes(b, encFrames[idx], compression, zDec, &gzDec)
		bar := &colarspb.BatchArrowRecords{}
		testutil.Ok(b, proto.Unmarshal(dec, bar))
		ms, err := consumers[sb.shardID].MetricsFrom(bar)
		testutil.Ok(b, err)
		if !b.IsBenchmark() {
			var pts int
			for _, m := range ms {
				pts += m.DataPointCount()
			}
			testutil.Equals(b, plan.batchSize, pts)
		}
	}
	reportShardingMetrics(b, avgBytes, plan, 0, 0)
}

func benchShardedOTAPUnaryDecode(
	b testutil.TB,
	data *preparedShardingData,
	compression Compression,
) {
	b.Helper()

	plan := data.nhcbPlan
	zEnc, err := zstd.NewWriter(nil, zstd.WithEncoderLevel(zstd.SpeedFastest))
	testutil.Ok(b, err)
	b.Cleanup(func() { _ = zEnc.Close() })
	gzEnc, err := gzip.NewWriterLevel(nil, gzip.DefaultCompression)
	testutil.Ok(b, err)

	opts := otapProducerOptions(compression)
	sampleN := min(len(plan.activeShards), len(data.pmetrics))
	encFrames := make([][]byte, sampleN)
	var totalBytes int64
	for i := range sampleN {
		p := arrow_record.NewProducerWithOptions(opts...)
		bar, err := p.BatchArrowRecordsFromMetrics(data.pmetrics[i])
		testutil.Ok(b, err)
		raw, err := proto.Marshal(bar)
		testutil.Ok(b, err)
		enc := compressBytes(b, raw, compression, zEnc, gzEnc)
		encFrames[i] = enc
		totalBytes += int64(len(enc))
		testutil.Ok(b, p.Close())
	}
	avgBytes := float64(totalBytes) / float64(sampleN)

	zDec, err := zstd.NewReader(nil)
	testutil.Ok(b, err)
	b.Cleanup(zDec.Close)
	var gzDec gzip.Reader

	b.ReportAllocs()
	b.ResetTimer()
	for i := range b.N() {
		dec := decompressBytes(b, encFrames[i%len(encFrames)], compression, zDec, &gzDec)
		bar := &colarspb.BatchArrowRecords{}
		testutil.Ok(b, proto.Unmarshal(dec, bar))
		c := arrow_record.NewConsumer()
		ms, err := c.MetricsFrom(bar)
		testutil.Ok(b, err)
		if !b.IsBenchmark() {
			var pts int
			for _, m := range ms {
				pts += m.DataPointCount()
			}
			testutil.Equals(b, plan.batchSize, pts)
		}
		testutil.Ok(b, c.Close())
	}
	reportShardingMetrics(b, avgBytes, plan, 0, 0)
}

// Recommended CLI invocation:
//
//	export bench=bench-sharding-transport-12-2026 && go test \
//	    -run '^$' -bench '^BenchmarkShardingTransport' \
//	    -benchtime 200ms -count 6 -cpu 2 -timeout 999m -benchmem \
//	| tee ${bench}.txt
func BenchmarkShardingTransport(b *testing.B) {
	benchmarkShardingTransport(testutil.NewTB(b))
}

func TestBenchmarkShardingTransport(t *testing.T) {
	benchmarkShardingTransport(testutil.NewTB(t))
}

func benchmarkShardingTransport(b testutil.TB) {
	b.Helper()

	registerGRPCCompressors()

	for _, batchSize := range shardingBatchSizes {
		b.Run(fmt.Sprintf("batch=%d", batchSize), func(b testutil.TB) {
			for _, mode := range allShardingModes {
				b.Run(fmt.Sprintf("sharding=%s", mode.name), func(b testutil.TB) {
					data := getPreparedShardingData(batchSize, mode)

					for _, compr := range allCompressions {
						b.Run(fmt.Sprintf("compression=%s", compr), func(b testutil.TB) {
							for _, httpVer := range []string{"http1", "http2"} {
								b.Run(fmt.Sprintf("proto=io.prometheus.write.v2.Request+nhcb/transport=%s", httpVer), func(b testutil.TB) {
									benchShardedHTTPTransport(b, data.v2NHCBMsgs, data.nhcbPlan, func() vtprotobufEnhancedMessage {
										return &writev2.Request{}
									}, nil, compr, httpVer == "http2")
								})
								b.Run(fmt.Sprintf("proto=io.prometheus.write.v2.Request+nhcb-help/transport=%s", httpVer), func(b testutil.TB) {
									benchShardedHTTPTransport(b, data.v2NoHelpMsgs, data.nhcbPlan, func() vtprotobufEnhancedMessage {
										return &writev2.Request{}
									}, nil, compr, httpVer == "http2")
								})
								b.Run(fmt.Sprintf("proto=opentelemetry.proto.collector.metrics.v1.ExportMetricsServiceRequest/transport=%s", httpVer), func(b testutil.TB) {
									benchShardedHTTPTransport(b, data.otlpVTMsgs, data.nhcbPlan, func() vtprotobufEnhancedMessage {
										return &colmetricsv1.ExportMetricsServiceRequest{}
									}, &colmetricsv1.ExportMetricsServiceResponse{}, compr, httpVer == "http2")
								})
							}
							b.Run("proto=opentelemetry.proto.collector.metrics.v1.ExportMetricsServiceRequest/transport=grpc", func(b testutil.TB) {
								benchShardedGRPCTransport(b, data.otlpMsgs, data.nhcbPlan, compr)
							})
							b.Run("proto=otap-stream/transport=grpc-stream", func(b testutil.TB) {
								benchShardedOTAPGRPCTransport(b, data, compr)
							})
						})
					}
				})
			}
		})
	}
}

func benchShardedHTTPTransport(
	b testutil.TB,
	msgs []vtprotobufEnhancedMessage,
	plan shardStreamPlan,
	newReqMsg func() vtprotobufEnhancedMessage,
	respMsg vtprotobufEnhancedMessage,
	compression Compression,
	useHTTP2 bool,
) {
	b.Helper()

	srvZ, err := zstd.NewReader(nil)
	testutil.Ok(b, err)
	b.Cleanup(srvZ.Close)
	var (
		srvGz gzip.Reader
		srvMu sync.Mutex
	)

	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		srvMu.Lock()
		defer srvMu.Unlock()

		encBody, err := io.ReadAll(r.Body)
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		decBody := decompressBytes(b, encBody, Compression(r.Header.Get("Content-Encoding")), srvZ, &srvGz)
		reqOut := newReqMsg()
		if err := reqOut.UnmarshalVT(decBody); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}

		if respMsg != nil {
			respBytes, err := respMsg.MarshalVT()
			if err != nil {
				http.Error(w, err.Error(), http.StatusInternalServerError)
				return
			}
			w.Header().Set("Content-Type", "application/x-protobuf")
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write(respBytes)
			return
		}
		w.WriteHeader(http.StatusNoContent)
	})

	l, err := net.Listen("tcp", "127.0.0.1:0")
	testutil.Ok(b, err)

	var srvHandler http.Handler = handler
	if useHTTP2 {
		srvHandler = h2c.NewHandler(handler, &http2.Server{})
	}
	srv := &http.Server{Handler: srvHandler}
	go func() { _ = srv.Serve(l) }()
	b.Cleanup(func() { _ = srv.Close() })

	var rt http.RoundTripper
	if useHTTP2 {
		h2t := &http2.Transport{
			AllowHTTP: true,
			DialTLSContext: func(ctx context.Context, network, addr string, _ *tls.Config) (net.Conn, error) {
				var d net.Dialer
				return d.DialContext(ctx, network, addr)
			},
		}
		b.Cleanup(h2t.CloseIdleConnections)
		rt = h2t
	} else {
		h1t := &http.Transport{MaxIdleConnsPerHost: 10}
		b.Cleanup(h1t.CloseIdleConnections)
		rt = h1t
	}
	client := &http.Client{Transport: rt}
	url := "http://" + l.Addr().String() + "/v1/metrics"

	z, err := zstd.NewWriter(nil, zstd.WithEncoderLevel(zstd.SpeedFastest))
	testutil.Ok(b, err)
	b.Cleanup(func() { _ = z.Close() })
	gz, err := gzip.NewWriterLevel(nil, gzip.DefaultCompression)
	testutil.Ok(b, err)

	ctx := context.Background()
	sendMsg := func(msg vtprotobufEnhancedMessage) int {
		out, err := msg.MarshalVT()
		testutil.Ok(b, err)
		out = compressBytes(b, out, compression, z, gz)

		req, err := http.NewRequestWithContext(ctx, http.MethodPost, url, bytes.NewReader(out))
		testutil.Ok(b, err)
		req.Header.Set("Content-Type", "application/x-protobuf")
		req.Header.Set("Content-Encoding", string(compression))

		resp, err := client.Do(req)
		testutil.Ok(b, err)
		if respMsg != nil {
			respBody, err := io.ReadAll(resp.Body)
			testutil.Ok(b, err)
			testutil.Equals(b, http.StatusOK, resp.StatusCode)
			decResp := &colmetricsv1.ExportMetricsServiceResponse{}
			testutil.Ok(b, decResp.UnmarshalVT(respBody))
		} else {
			_, err = io.Copy(io.Discard, resp.Body)
			testutil.Ok(b, err)
			testutil.Equals(b, http.StatusNoContent, resp.StatusCode)
		}
		testutil.Ok(b, resp.Body.Close())
		return len(out)
	}

	var totalBytes int64
	for _, msg := range msgs {
		out, err := msg.MarshalVT()
		testutil.Ok(b, err)
		totalBytes += int64(len(compressBytes(b, out, compression, z, gz)))
	}
	avgBytes := float64(totalBytes) / float64(len(msgs))
	_ = sendMsg(msgs[0])

	b.ReportAllocs()
	b.ResetTimer()
	for i := range b.N() {
		_ = sendMsg(msgs[i%len(msgs)])
	}
	reportShardingMetrics(b, avgBytes, plan, 0, 0)
}

func benchShardedGRPCTransport(
	b testutil.TB,
	msgs []*colmetricsv1.ExportMetricsServiceRequest,
	plan shardStreamPlan,
	compression Compression,
) {
	b.Helper()

	l, err := net.Listen("tcp", "127.0.0.1:0")
	testutil.Ok(b, err)

	insec := insecure.NewCredentials()
	grpcSrv := grpc.NewServer(
		grpc.Creds(insec),
		grpc.ForceServerCodec(vtprotoCodec{}),
		grpc.MaxRecvMsgSize(64*1024*1024),
	)
	colmetricsv1.RegisterMetricsServiceServer(grpcSrv, &noopOTLPServer{})
	go func() { _ = grpcSrv.Serve(l) }()
	b.Cleanup(grpcSrv.Stop)

	callOpts := []grpc.CallOption{grpc.ForceCodec(vtprotoCodec{})}
	if compression != CompressionNone && compression != "" {
		callOpts = append(callOpts, grpc.UseCompressor(string(compression)))
	}

	cc, err := grpc.NewClient(
		l.Addr().String(),
		grpc.WithTransportCredentials(insec),
		grpc.WithDefaultCallOptions(callOpts...),
	)
	testutil.Ok(b, err)
	b.Cleanup(func() { _ = cc.Close() })

	client := colmetricsv1.NewMetricsServiceClient(cc)
	ctx := context.Background()

	var totalBytes int64
	for _, msg := range msgs {
		totalBytes += int64(len(encodeMsg(b, msg, compression)))
	}
	avgBytes := float64(totalBytes) / float64(len(msgs))

	_, err = client.Export(ctx, msgs[0])
	testutil.Ok(b, err)

	b.ReportAllocs()
	b.ResetTimer()
	for i := range b.N() {
		_, err := client.Export(ctx, msgs[i%len(msgs)])
		testutil.Ok(b, err)
	}
	reportShardingMetrics(b, avgBytes, plan, 0, 0)
}

type arrowMetricsStreamServer struct {
	colarspb.UnimplementedArrowMetricsServiceServer
}

func (s *arrowMetricsStreamServer) ArrowMetrics(stream colarspb.ArrowMetricsService_ArrowMetricsServer) error {
	consumer := arrow_record.NewConsumer()
	defer func() { _ = consumer.Close() }()

	for {
		bar, err := stream.Recv()
		if err == io.EOF {
			return nil
		}
		if err != nil {
			return err
		}
		if _, err := consumer.MetricsFrom(bar); err != nil {
			return err
		}
		if err := stream.Send(&colarspb.BatchStatus{
			BatchId:    bar.BatchId,
			StatusCode: colarspb.StatusCode_OK,
		}); err != nil {
			return err
		}
	}
}

func benchShardedOTAPGRPCTransport(
	b testutil.TB,
	data *preparedShardingData,
	compression Compression,
) {
	b.Helper()

	plan := data.nhcbPlan
	l, err := net.Listen("tcp", "127.0.0.1:0")
	testutil.Ok(b, err)

	insec := insecure.NewCredentials()
	grpcSrv := grpc.NewServer(
		grpc.Creds(insec),
		grpc.MaxRecvMsgSize(64*1024*1024),
	)
	colarspb.RegisterArrowMetricsServiceServer(grpcSrv, &arrowMetricsStreamServer{})
	go func() { _ = grpcSrv.Serve(l) }()
	b.Cleanup(grpcSrv.Stop)

	var callOpts []grpc.CallOption
	if compression != CompressionNone && compression != "" {
		callOpts = append(callOpts, grpc.UseCompressor(string(compression)))
	}

	cc, err := grpc.NewClient(
		l.Addr().String(),
		grpc.WithTransportCredentials(insec),
		grpc.WithDefaultCallOptions(callOpts...),
	)
	testutil.Ok(b, err)
	b.Cleanup(func() { _ = cc.Close() })

	client := colarspb.NewArrowMetricsServiceClient(cc)
	ctx, cancel := context.WithCancel(context.Background())
	b.Cleanup(cancel)

	// Open one persistent ArrowMetrics bidirectional stream and Producer per
	// active shard, matching a sharded remote-write sender.
	producers := make([]*arrow_record.Producer, plan.numShards)
	streams := make([]colarspb.ArrowMetricsService_ArrowMetricsClient, plan.numShards)
	for _, shardID := range plan.activeShards {
		p := newOTAPProducer(b, compression)
		st, err := client.ArrowMetrics(ctx)
		testutil.Ok(b, err)
		b.Cleanup(func() { _ = st.CloseSend() })

		for _, wm := range data.warmupPmetrics[shardID] {
			bar, err := p.BatchArrowRecordsFromMetrics(wm)
			testutil.Ok(b, err)
			testutil.Ok(b, st.Send(bar))
			status, err := st.Recv()
			testutil.Ok(b, err)
			testutil.Equals(b, colarspb.StatusCode_OK, status.StatusCode)
		}
		producers[shardID] = p
		streams[shardID] = st
	}

	// Send one steady-state pass during warmup to measure exact compressed wire
	// payload size per message across all shards.
	zEnc, err := zstd.NewWriter(nil, zstd.WithEncoderLevel(zstd.SpeedFastest))
	testutil.Ok(b, err)
	b.Cleanup(func() { _ = zEnc.Close() })
	gzEnc, err := gzip.NewWriterLevel(nil, gzip.DefaultCompression)
	testutil.Ok(b, err)

	var totalBytes int64
	for i, sb := range plan.steadyInterleaved {
		bar, err := producers[sb.shardID].BatchArrowRecordsFromMetrics(data.pmetrics[i])
		testutil.Ok(b, err)
		raw, err := proto.Marshal(bar)
		testutil.Ok(b, err)
		totalBytes += int64(len(compressBytes(b, raw, compression, zEnc, gzEnc)))

		testutil.Ok(b, streams[sb.shardID].Send(bar))
		status, err := streams[sb.shardID].Recv()
		testutil.Ok(b, err)
		testutil.Equals(b, colarspb.StatusCode_OK, status.StatusCode)
	}
	avgBytes := float64(totalBytes) / float64(len(data.pmetrics))

	timedPmetrics := clonePmetrics(data.pmetrics)
	var pass uint64 = 1
	rotatePmetricTraceIDs(timedPmetrics, pass)

	b.ReportAllocs()
	b.ResetTimer()
	for i := range b.N() {
		idx := i % len(timedPmetrics)
		if i > 0 && idx == 0 {
			b.StopTimer()
			pass++
			rotatePmetricTraceIDs(timedPmetrics, pass)
			b.StartTimer()
		}
		sb := plan.steadyInterleaved[idx]
		bar, err := producers[sb.shardID].BatchArrowRecordsFromMetrics(timedPmetrics[idx])
		testutil.Ok(b, err)
		testutil.Ok(b, streams[sb.shardID].Send(bar))
		status, err := streams[sb.shardID].Recv()
		testutil.Ok(b, err)
		testutil.Equals(b, colarspb.StatusCode_OK, status.StatusCode)
	}
	reportShardingMetrics(b, avgBytes, plan, 0, 0)
}
