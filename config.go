package pinpoint

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"math"
	"os"
	"path/filepath"
	"reflect"
	"runtime/debug"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"

	"github.com/sirupsen/logrus"
	"golang.org/x/time/rate"
	"gopkg.in/yaml.v3"
)

// Config option keys
const (
	CfgAppName                             = "ApplicationName"
	CfgAppType                             = "ApplicationType"
	CfgAgentName                           = "AgentName"
	CfgCollectorHost                       = "Collector.Host"
	CfgCollectorAgentPort                  = "Collector.AgentPort"
	CfgCollectorSpanPort                   = "Collector.SpanPort"
	CfgCollectorStatPort                   = "Collector.StatPort"
	CfgCollectorAgentInfoRefreshInterval   = "Collector.AgentInfo.RefreshInterval"
	CfgCollectorAgentInfoSendRetryInterval = "Collector.AgentInfo.SendRetryInterval"
	CfgCollectorAgentInfoMaxTryPerAttempt  = "Collector.AgentInfo.MaxTryPerAttempt"
	// Collector.AgentInfo.SendArgs says whether the process's command line
	// arguments go to the collector with the agent information.
	CfgCollectorAgentInfoSendArgs = "Collector.AgentInfo.SendArgs"

	// The duration keys below are in milliseconds without a "Ms" suffix,
	// following the other millisecond keys (Stat.CollectInterval,
	// Collector.Grpc.SpanBatchFlushInterval).
	CfgCollectorGrpcKeepAliveTime               = "Collector.Grpc.KeepAliveTime"
	CfgCollectorGrpcKeepAliveTimeout            = "Collector.Grpc.KeepAliveTimeout"
	CfgCollectorGrpcKeepAlivePermitWithoutCalls = "Collector.Grpc.KeepAlivePermitWithoutCalls"
	CfgCollectorGrpcMaxSendMessageSize          = "Collector.Grpc.MaxSendMessageSize"
	CfgCollectorGrpcMaxReceiveMessageSize       = "Collector.Grpc.MaxReceiveMessageSize"
	CfgCollectorGrpcFlowControlWindow           = "Collector.Grpc.FlowControlWindow"
	CfgCollectorGrpcWriteBufferSize             = "Collector.Grpc.WriteBufferSize"
	CfgCollectorGrpcMaxHeaderListSize           = "Collector.Grpc.MaxHeaderListSize"
	CfgCollectorGrpcSslEnable                   = "Collector.Grpc.SslEnable"
	CfgCollectorGrpcTrustCertFilePath           = "Collector.Grpc.TrustCertFilePath"
	// How long a collector connection and a long-lived stream may live before
	// they are renewed, both in milliseconds; 0 (the default) disables the renewal.
	CfgCollectorGrpcConnectionMaxAge = "Collector.Grpc.ConnectionMaxAge"
	CfgCollectorGrpcStreamMaxAge     = "Collector.Grpc.StreamMaxAge"
	// Channel idle timeout in milliseconds; 0 (the default) disables idling.
	CfgCollectorGrpcIdleTimeout = "Collector.Grpc.IdleTimeout"
	// Collector.Grpc.DnsResolverEnable picks the gRPC name resolver for the
	// collector target: the default dns resolver, or the legacy passthrough
	// scheme. Only a rollback lever - see connectCollector in grpc.go.
	CfgCollectorGrpcDnsResolverEnable = "Collector.Grpc.DnsResolverEnable"
	// Collector.Grpc.SenderQueueSize sizes the metadata queue (metaChan). The
	// retry schedule has a fixed bound of its own (metaRetryQueueSize in
	// grpc.go), not this one.
	CfgCollectorGrpcSenderQueueSize = "Collector.Grpc.SenderQueueSize"
	// Collector.Grpc.Compression compresses the span batches and the stat
	// stream, the two Java agent keys
	// profiler.transport.grpc.span.batch-sender.compression and
	// profiler.transport.grpc.stat.sender.compression in one.
	CfgCollectorGrpcCompression = "Collector.Grpc.Compression"
	// Collector.Grpc.SpanBatch* tune the unary SendSpanBatch sender.
	CfgCollectorGrpcSpanBatchSize                  = "Collector.Grpc.SpanBatchSize"
	CfgCollectorGrpcSpanBatchFlushInterval         = "Collector.Grpc.SpanBatchFlushInterval"
	CfgCollectorGrpcSpanBatchCollectDeadline       = "Collector.Grpc.SpanBatchCollectDeadline"
	CfgCollectorGrpcSpanBatchMaxConcurrentRequests = "Collector.Grpc.SpanBatchMaxConcurrentRequests"

	CfgLogLevel                   = "Log.Level"
	CfgLogOutput                  = "Log.Output"
	CfgLogMaxSize                 = "Log.MaxSize"
	CfgLogMaxBackups              = "Log.MaxBackups"
	CfgSamplingType               = "Sampling.Type"
	CfgSamplingCounterRate        = "Sampling.CounterRate"
	CfgSamplingPercentRate        = "Sampling.PercentRate"
	CfgSamplingNewThroughput      = "Sampling.NewThroughput"
	CfgSamplingContinueThroughput = "Sampling.ContinueThroughput"
	CfgSpanQueueSize              = "Span.QueueSize"
	CfgSpanEventChunkSize         = "Span.EventChunkSize"
	CfgSpanMaxCallStackDepth      = "Span.MaxCallStackDepth"
	CfgSpanMaxCallStackSequence   = "Span.MaxCallStackSequence"
	CfgSpanIgnoreErrors           = "Span.IgnoreErrors"
	CfgSpanErrorMark              = "Span.ErrorMark"
	CfgSpanErrorMarkExclude       = "Span.ErrorMarkExclude"
	CfgStatCollectInterval        = "Stat.CollectInterval"
	CfgStatBatchCount             = "Stat.BatchCount"
	CfgStatQueueSize              = "Stat.QueueSize"
	CfgIsContainerEnv             = "IsContainerEnv"
	CfgServerInfo                 = "ServerInfo"
	CfgConfigFile                 = "ConfigFile"
	CfgActiveProfile              = "ActiveProfile"
	CfgSQLTraceBindValue          = "SQL.TraceBindValue"
	CfgSQLMaxBindValueSize        = "SQL.MaxBindValueSize"
	CfgSQLTraceCommit             = "SQL.TraceCommit"
	CfgSQLTraceRollback           = "SQL.TraceRollback"
	CfgSQLTraceQueryStat          = "SQL.TraceQueryStat"
	CfgSQLEnableRawSqlCache       = "SQL.EnableRawSqlCache"
	CfgSQLCacheSize               = "SQL.CacheSize"
	CfgSQLCacheLengthLimit        = "SQL.CacheLengthLimit"
	CfgSQLCacheExpireHours        = "SQL.CacheExpireHours"
	CfgSQLErrorCount              = "SQL.ErrorCount"
	CfgSQLRemoveComments          = "SQL.RemoveComments"
	CfgEnable                     = "Enable"
	CfgHttpUrlStatEnable          = "Http.UrlStat.Enable"
	CfgHttpUrlStatLimitSize       = "Http.UrlStat.LimitSize"
	CfgHttpUrlStatQueueSize       = "Http.UrlStat.QueueSize"
	CfgHttpUrlStatWithMethod      = "Http.UrlStat.WithMethod"
	CfgErrorTraceCallStack        = "Error.TraceCallStack"
	CfgErrorCallStackDepth        = "Error.CallStackDepth"
	CfgErrorNewThroughput         = "Error.NewThroughput"
	CfgErrorMaxChainDepth         = "Error.MaxChainDepth"
	CfgUIDVersion                 = "Uid.Version"
	CfgTraceIdVersion             = "TraceId.Version"
	CfgServiceName                = "ServiceName"
	CfgClusterNamespace           = "ClusterNamespace"
	CfgApiKey                     = "ApiKey"
)

const (
	cfgIdPattern        = "[a-zA-Z0-9\\._\\-]+"
	samplingTypeCounter = "COUNTER"
	samplingTypePercent = "PERCENT"
	// samplingTypeCounting is another name of the counter sampler, so a config
	// that spells it COUNTING does not take the fallback path; the percent
	// sampler is named PERCENT already and needs no alias.
	samplingTypeCounting = "COUNTING"
	// Collector.Grpc.Compression values, those of the Java agent.
	compressionGzip = "gzip"
	compressionNone = "none"

	defaultErrorCallStackDepth = 32
	// defaultLogMaxBackups keeps the on-disk footprint of a library's log small
	// (Log.MaxSize x 2).
	defaultLogMaxBackups = 1
	// The whole cause chain a span walks is recorded by default; lowering this
	// would drop links applications already see, so it stays a knob.
	defaultErrorMaxChainDepth = maxCauserDepth
	// New exception chains recorded per second.
	defaultErrorNewThroughput = 1000
	// Bound the per-error runtime.Callers allocation. This option is dynamic
	// and can come from a config file, so an accidental huge value must not turn
	// one instrumented error into an allocation spike or a makeslice panic in
	// traceCallStack's make([]uintptr, depth).
	maxErrorCallStackDepth = 1024

	// Entries per SQL cache; the api and error caches keep cacheSize instead.
	defaultSqlCacheSize = 1024
	// The upper bound keeps a typo from letting the caches grow to gigabytes:
	// the raw SQL cache holds up to this many texts shorter than
	// SQL.CacheLengthLimit, each with its normalization, and as many longer
	// statements by hash with parameters shorter than the limit, while the id
	// and UID caches key on a 16-byte statement hash.
	maxSqlCacheSize = 65536

	// The bind value budget of one SQL span event: it bounds the whole list,
	// not each value.
	defaultSqlMaxBindValueSize = 1024
	// The ceiling on SQL.MaxBindValueSize. Values above the default remain
	// available up to this bound.
	//
	// Not unbounded, though. Bind values ride on the span itself, one
	// annotation per SQL span event, and a span message whose serialized size
	// passes Collector.Grpc.MaxSendMessageSize fits in no request: the batch
	// sender drops it whole (splitSpanMessages), not just its bind values.
	// A sixteenth of the 4MiB default message size still leaves room for 16
	// span events carrying bind values at the limit, and is 256x the default -
	// past any real "let me see the long bind value" need.
	maxSqlBindValueSize = grpcMaxMessageSize / 16

	// SQL at or above this many bytes is memoized by its hash, without its
	// text, and only when its parameters are shorter than this; the id and UID
	// caches key on the statement hash and ignore the limit.
	defaultSqlCacheLengthLimit = 2048
	// Seven days.
	defaultSqlCacheExpireHours = 168
	// 100 years. An expiry this long is already "never" in practice, and the
	// bound keeps hours * time.Hour from overflowing the Duration.
	maxSqlCacheExpireHours = 24 * 365 * 100
	// 100 years in milliseconds, the ceiling of the millisecond duration
	// options without one of their own: past about 292 years ms *
	// time.Millisecond overflows the Duration, and the stream max age jitter
	// scales it by up to 1.1 on top. An int64, so it still compiles where int
	// is 32 bits and cannot reach it.
	maxDurationOptionMs int64 = 100 * 365 * 24 * 60 * 60 * 1000

	// How many queries one trace may run before it is marked failed; 0 turns
	// the check off.
	defaultSqlErrorCount = 100

	// Upper bounds for queue sizes and stat collection settings.
	maxQueueSize           = 65536
	minStatCollectInterval = 1000
	// A collection interval outside this range falls back to the 5000 ms default.
	maxStatCollectInterval = 10000
	maxStatBatchCount      = 100

	// Default depth of the metadata send queue.
	defaultMetaQueueSize = 1000
)

// Config value type
const (
	CfgInt int = iota
	CfgFloat
	CfgBool
	CfgString
	CfgStringSlice
)

type cfgMapItem struct {
	value        any
	defaultValue any
	// baseValue is the value NewConfig had before it read the config file: the
	// ConfigOption's, or the registered default. A dynamic option the file
	// stops setting goes back to it on reload.
	baseValue any
	valueType int
	cmdKey    string // the --pinpoint- flag name
	envKey    string // the PINPOINT_GO_ variable name
	dynamic   bool
	source    int
}

// Where a config value came from, in ascending precedence. A reload only
// restages keys whose source is at or below cfgSrcProfile.
const (
	cfgSrcDefault = iota // default or ConfigOption
	cfgSrcFile
	cfgSrcProfile
	cfgSrcEnv
	cfgSrcCmd
	cfgSrcAPI
)

var (
	cfgBaseMap map[string]*cfgMapItem
)

func initConfig() {
	cfgBaseMap = make(map[string]*cfgMapItem, 0)

	AddConfig(CfgAppName, CfgString, "", false)
	AddConfig(CfgAppType, CfgInt, ServiceTypeGoApp, false)
	AddConfig(CfgAgentName, CfgString, "", false)
	AddConfig(CfgCollectorHost, CfgString, "localhost", false)
	AddConfig(CfgCollectorAgentPort, CfgInt, 9991, false)
	AddConfig(CfgCollectorSpanPort, CfgInt, 9993, false)
	AddConfig(CfgCollectorStatPort, CfgInt, 9992, false)
	AddConfig(CfgCollectorAgentInfoRefreshInterval, CfgInt, defaultAgentInfoRefreshInterval, false)
	AddConfig(CfgCollectorAgentInfoSendRetryInterval, CfgInt, defaultAgentInfoSendRetryInterval, false)
	AddConfig(CfgCollectorAgentInfoMaxTryPerAttempt, CfgInt, defaultAgentInfoMaxTryPerAttempt, false)
	AddConfig(CfgCollectorAgentInfoSendArgs, CfgBool, true, false)
	AddConfig(CfgCollectorGrpcKeepAliveTime, CfgInt, grpcKeepAliveTime, false)
	AddConfig(CfgCollectorGrpcKeepAliveTimeout, CfgInt, grpcKeepAliveTimeout, false)
	AddConfig(CfgCollectorGrpcKeepAlivePermitWithoutCalls, CfgBool, grpcKeepAlivePermitWithoutCalls, false)
	AddConfig(CfgCollectorGrpcMaxSendMessageSize, CfgInt, grpcMaxMessageSize, false)
	AddConfig(CfgCollectorGrpcMaxReceiveMessageSize, CfgInt, grpcMaxMessageSize, false)
	AddConfig(CfgCollectorGrpcFlowControlWindow, CfgInt, grpcFlowControlWindow, false)
	AddConfig(CfgCollectorGrpcWriteBufferSize, CfgInt, grpcWriteBufferSize, false)
	AddConfig(CfgCollectorGrpcMaxHeaderListSize, CfgInt, grpcMaxHeaderListSize, false)
	AddConfig(CfgCollectorGrpcSslEnable, CfgBool, false, false)
	AddConfig(CfgCollectorGrpcTrustCertFilePath, CfgString, "", false)
	AddConfig(CfgCollectorGrpcConnectionMaxAge, CfgInt, grpcConnectionMaxAge, false)
	AddConfig(CfgCollectorGrpcStreamMaxAge, CfgInt, grpcStreamMaxAge, false)
	AddConfig(CfgCollectorGrpcIdleTimeout, CfgInt, grpcIdleTimeout, false)
	AddConfig(CfgCollectorGrpcDnsResolverEnable, CfgBool, true, false)
	AddConfig(CfgCollectorGrpcSenderQueueSize, CfgInt, defaultMetaQueueSize, false)
	AddConfig(CfgCollectorGrpcCompression, CfgString, compressionGzip, false)
	AddConfig(CfgLogLevel, CfgString, "info", true)
	AddConfig(CfgLogOutput, CfgString, "stdout", true)
	AddConfig(CfgLogMaxSize, CfgInt, 10, true)
	AddConfig(CfgLogMaxBackups, CfgInt, defaultLogMaxBackups, true)
	AddConfig(CfgSamplingType, CfgString, samplingTypeCounter, true)
	AddConfig(CfgSamplingCounterRate, CfgInt, 1, true)
	AddConfig(CfgSamplingPercentRate, CfgFloat, 100, true)
	AddConfig(CfgSamplingNewThroughput, CfgInt, 0, true)
	AddConfig(CfgSamplingContinueThroughput, CfgInt, 0, true)
	AddConfig(CfgSpanQueueSize, CfgInt, defaultQueueSize, false)
	AddConfig(CfgCollectorGrpcSpanBatchSize, CfgInt, defaultSpanBatchSize, false)
	AddConfig(CfgCollectorGrpcSpanBatchFlushInterval, CfgInt, defaultSpanBatchFlushInterval, false)
	AddConfig(CfgCollectorGrpcSpanBatchCollectDeadline, CfgInt, defaultSpanBatchCollectDeadline, false)
	AddConfig(CfgCollectorGrpcSpanBatchMaxConcurrentRequests, CfgInt, defaultSpanBatchMaxConcurrentRequests, false)
	AddConfig(CfgSpanEventChunkSize, CfgInt, defaultEventChunkSize, true)
	AddConfig(CfgSpanMaxCallStackDepth, CfgInt, defaultEventDepth, true)
	AddConfig(CfgSpanMaxCallStackSequence, CfgInt, defaultEventSequence, true)
	AddConfig(CfgSpanIgnoreErrors, CfgStringSlice, []string{}, true)
	AddConfig(CfgSpanErrorMark, CfgStringSlice, []string{}, true)
	AddConfig(CfgSpanErrorMarkExclude, CfgStringSlice, []string{}, true)
	AddConfig(CfgStatCollectInterval, CfgInt, 5000, false)
	AddConfig(CfgStatBatchCount, CfgInt, 6, false)
	AddConfig(CfgStatQueueSize, CfgInt, defaultQueueSize, false)
	AddConfig(CfgIsContainerEnv, CfgBool, false, false)
	AddConfig(CfgServerInfo, CfgString, "", false)
	AddConfig(CfgConfigFile, CfgString, "", false)
	AddConfig(CfgActiveProfile, CfgString, "", false)
	AddConfig(CfgSQLTraceBindValue, CfgBool, true, true)
	AddConfig(CfgSQLMaxBindValueSize, CfgInt, defaultSqlMaxBindValueSize, true)
	AddConfig(CfgSQLTraceCommit, CfgBool, true, true)
	AddConfig(CfgSQLTraceRollback, CfgBool, true, true)
	AddConfig(CfgSQLTraceQueryStat, CfgBool, false, true)
	AddConfig(CfgSQLEnableRawSqlCache, CfgBool, true, true)
	AddConfig(CfgSQLCacheSize, CfgInt, defaultSqlCacheSize, false)
	AddConfig(CfgSQLCacheLengthLimit, CfgInt, defaultSqlCacheLengthLimit, false)
	AddConfig(CfgSQLCacheExpireHours, CfgInt, defaultSqlCacheExpireHours, false)
	AddConfig(CfgSQLErrorCount, CfgInt, defaultSqlErrorCount, true)
	AddConfig(CfgSQLRemoveComments, CfgBool, true, false)
	AddConfig(CfgEnable, CfgBool, true, false)
	AddConfig(CfgHttpUrlStatEnable, CfgBool, false, true)
	AddConfig(CfgHttpUrlStatLimitSize, CfgInt, 1000, true)
	AddConfig(CfgHttpUrlStatQueueSize, CfgInt, defaultQueueSize, false)
	AddConfig(CfgHttpUrlStatWithMethod, CfgBool, false, true)
	AddConfig(CfgErrorTraceCallStack, CfgBool, false, true)
	AddConfig(CfgErrorCallStackDepth, CfgInt, defaultErrorCallStackDepth, true)
	AddConfig(CfgErrorNewThroughput, CfgInt, defaultErrorNewThroughput, true)
	AddConfig(CfgErrorMaxChainDepth, CfgInt, defaultErrorMaxChainDepth, true)
	AddConfig(CfgUIDVersion, CfgString, "v4", false)
	AddConfig(CfgTraceIdVersion, CfgInt, 1, false)
	AddConfig(CfgServiceName, CfgString, "", false)
	AddConfig(CfgClusterNamespace, CfgString, "", false)
	AddConfig(CfgApiKey, CfgString, "", false)
}

// AddConfig adds a configuration item.
//
// Call it only during package initialization (an init function), before any
// NewConfig call: it writes the unsynchronized package-global registry that
// NewConfig reads, so a concurrent call at runtime is a data race.
func AddConfig(cfgName string, valueType int, defaultValue any, dynamic bool) {
	item := &cfgMapItem{
		value:        defaultValue,
		defaultValue: defaultValue,
		valueType:    valueType,
		cmdKey:       "pinpoint-" + strings.ReplaceAll(strings.ToLower(cfgName), ".", "-"),
		envKey:       "PINPOINT_GO_" + strings.ReplaceAll(strings.ToUpper(cfgName), ".", "_"),
		dynamic:      dynamic,
	}
	cfgBaseMap[cfgName] = item
	// The noop agent's Config was copied from the registry when this package
	// initialized, which is before any plugin's init function could register
	// its options: a plugin that reads them through GetConfig() while no agent
	// exists - before NewAgent, or in its own tests - saw zero values in place
	// of its defaults. The item is added to that Config as well.
	if defaultNoopAgent != nil && defaultNoopAgent.config != nil {
		defaultNoopAgent.config.addItem(cfgName, item)
	}
}

// addItem stages a registry item on a Config built before the item was
// registered, with its default as the value, and republishes.
func (config *Config) addItem(cfgName string, item *cfgMapItem) {
	config.mu.Lock()
	defer config.mu.Unlock()
	c := *item
	config.cfgMap[cfgName] = &c
	config.normalizeCfgValues()
	config.publish()
}

// Config holds agent configuration, for passing to NewAgent.
//
// Everything a config file reload can change lives in an immutable
// configSnapshot behind an atomic pointer. The Config value itself is handed
// out by GetConfig and held for the process lifetime, so its identity is
// stable; only the snapshot it points at is replaced.
type Config struct {
	// mu guards the cfgMap staging area and the reload callback list. Readers
	// never take it - they load the published snapshot instead - so only the
	// writers contend for it: startup, Set, AddReloadCallback, ReloadConfig and
	// the config file poller.
	mu       sync.Mutex
	cfgMap   map[string]*cfgMapItem
	callback []reloadCallback
	snapshot atomic.Pointer[configSnapshot]
	// static marks a Config that no watcher ever reloads - the noop agent's,
	// a process singleton that the global agent falls back to after Shutdown.
	// AddReloadCallback on it appends a callback that never runs, and a
	// plugin re-binding to the global agent after every NewAgent/Shutdown
	// cycle grew that list without bound. Such a Config keeps none.
	static bool
	// logCallbackOnce registers the logger's reload callbacks once per Config.
	logCallbackOnce sync.Once

	// serviceInfo holds the host's PServerMetaData.serviceInfo entries, set by
	// WithServiceInfo. It is not a cfgMap item: a list of named lists has no
	// spelling in a config file, a flag or an environment variable.
	serviceInfo []serviceInfo

	// watchMu owns the single restartable config file poller for this Config:
	// watcherStop ends its goroutine, watcherDone reports that it ended.
	watchMu       sync.Mutex
	watcherStop   chan struct{}
	watcherDone   chan struct{}
	configFileCfg *configFile // nil without a config file; its path is the file's

	containerCheck bool
	offGrpc        bool //for test
	objName        *objectName
}

// configSnapshot is the immutable view of the config that request goroutines
// read: the option values plus every component derived from them. A reload
// builds a whole new snapshot and publishes it with a single atomic store, so
// an in-flight request can never observe a half-applied reload.
type configSnapshot struct {
	values  map[string]any
	sampler *traceSampler
	// newExceptionLimiter caps how many new exception chains are recorded a
	// second; nil means unlimited.
	newExceptionLimiter *rate.Limiter

	collectUrlStat       bool              // CfgHttpUrlStatEnable
	urlStatLimitSize     int               // CfgHttpUrlStatLimitSize
	urlStatWithMethod    bool              // CfgHttpUrlStatWithMethod
	sqlTraceBindValue    bool              // CfgSQLTraceBindValue
	sqlMaxBindValueSize  int               // CfgSQLMaxBindValueSize
	sqlTraceCommit       bool              // CfgSQLTraceCommit
	sqlTraceRollback     bool              // CfgSQLTraceRollback
	sqlTraceQueryStat    bool              // CfgSQLTraceQueryStat
	sqlEnableRawSqlCache bool              // CfgSQLEnableRawSqlCache
	sqlErrorCount        int               // CfgSQLErrorCount
	spanEventChunkSize   int               // CfgSpanEventChunkSize
	spanMaxEventDepth    int32             // CfgSpanMaxCallStackDepth
	spanMaxEventSequence int32             // CfgSpanMaxCallStackSequence
	errorTraceCallStack  bool              // CfgErrorTraceCallStack
	errorCallStackDepth  int               // CfgErrorCallStackDepth
	errorIgnoreRules     []ignoreErrorRule // CfgSpanIgnoreErrors
	errorMaxChainDepth   int               // CfgErrorMaxChainDepth
	// errorMarkMask is the set of ErrorCategory bits allowed to fail a
	// transaction, resolved from CfgSpanErrorMark and CfgSpanErrorMarkExclude.
	// Zero means "unset" and reads as every category: a resolved mask always
	// carries ErrorCategoryUnknown, so zero can only come from a snapshot built
	// by hand rather than by NewConfig.
	errorMarkMask ErrorCategory // CfgSpanErrorMark, CfgSpanErrorMarkExclude
	// negativeMaxBind is a negative SQL.MaxBindValueSize as staged, published
	// as 0 with SQL.TraceBindValue off, and 0 when the size is not negative.
	// A publish warns only when it differs from the previous snapshot's, so a
	// size that stays negative is warned about once.
	negativeMaxBind int
}

// ignoreErrorRule is one parsed Span.IgnoreErrors entry, "<type>:<message>";
// an empty type or message matches anything.
type ignoreErrorRule struct {
	typeName        string
	messageContains string
}

func parseIgnoreErrorRules(entries []string) []ignoreErrorRule {
	rules := make([]ignoreErrorRule, 0, len(entries))
	for _, e := range entries {
		typ, msg, _ := strings.Cut(e, ":")
		typ, msg = strings.TrimSpace(typ), strings.TrimSpace(msg)
		if typ == "" && msg == "" {
			continue
		}
		rules = append(rules, ignoreErrorRule{typeName: typ, messageContains: msg})
	}
	return rules
}

// allErrorCategories is every cause a transaction can fail on: the mask an
// empty Span.ErrorMark resolves to.
const allErrorCategories = ErrorCategoryUnknown | ErrorCategoryException |
	ErrorCategoryHttpStatus | ErrorCategorySql

// errorCategoryBit maps one Span.ErrorMark / Span.ErrorMarkExclude entry to
// its ErrorCategory bit, matched case-insensitively. ErrorCategoryUnknown has
// no spelling on purpose: it is never selectable, because it is always on.
func errorCategoryBit(token string) ErrorCategory {
	switch strings.ToLower(token) {
	case "exception":
		return ErrorCategoryException
	case "http-status":
		return ErrorCategoryHttpStatus
	case "sql":
		return ErrorCategorySql
	}
	return 0
}

// toErrorCategoryMask folds a category list into a mask. Each entry is split
// on ',' and matched case-insensitively; an unrecognised token is a typo worth
// naming, since it silently widens or narrows which errors fail a transaction.
func toErrorCategoryMask(entries []string, cfgName string) ErrorCategory {
	var mask ErrorCategory
	for _, entry := range entries {
		for _, token := range strings.Split(entry, ",") {
			token = strings.TrimSpace(token)
			if token == "" {
				continue
			}
			if bit := errorCategoryBit(token); bit != 0 {
				mask |= bit
			} else {
				Log("config").Warnf("%s = %q is not a valid error category, ignoring it", cfgName, token)
			}
		}
	}
	return mask
}

// parseErrorMarkMask resolves Span.ErrorMark and Span.ErrorMarkExclude into
// the mask of categories allowed to fail a transaction. The exclude list is
// removed from that mask.
func parseErrorMarkMask(mark []string, exclude []string) ErrorCategory {
	marked := allErrorCategories
	if len(mark) > 0 {
		marked = toErrorCategoryMask(mark, CfgSpanErrorMark)
	}
	excluded := toErrorCategoryMask(exclude, CfgSpanErrorMarkExclude)
	// ErrorCategoryUnknown is always in the mask, excluded or not. It is the
	// category of a failure whose cause was not classified, so excluding it
	// would amount to "never fail a transaction" - which is not what either
	// key is for.
	return (marked &^ excluded) | ErrorCategoryUnknown
}

// marksError reports whether category is allowed to fail a transaction. An
// excluded category marks nothing at all - not even ErrorCategoryUnknown.
func (snapshot *configSnapshot) marksError(category ErrorCategory) bool {
	if snapshot.errorMarkMask == 0 {
		return true // unset, see the field comment
	}
	return snapshot.errorMarkMask&category != 0
}

// ignoreError reports whether err, or any error it wraps (the nextCause chain),
// matches a Span.IgnoreErrors rule. Such an error is still recorded as exception
// info but does not mark the span as failed. The type part of a rule matches the
// dynamic type string (reflect.TypeOf(err).String()) or the errorName given to
// SetError.
//
// The walk stops after maxCauserDepth links: the chain comes from a user error
// whose Unwrap() may return itself or an ancestor, and this runs on the request
// goroutine inside SetError.
func (snapshot *configSnapshot) ignoreError(err error, errName string) bool {
	if len(snapshot.errorIgnoreRules) == 0 {
		return false
	}
	for e, depth := err, 0; e != nil && depth < maxCauserDepth; e, depth = nextCause(e), depth+1 {
		// Computed on first use, per link: Error() on a wrapped chain allocates
		// and is O(depth) itself, and a rule matching on type alone, or on the
		// SetError name, never needs the message at all.
		var typ, msg string
		var haveTyp, haveMsg bool
		for _, r := range snapshot.errorIgnoreRules {
			if r.typeName != "" && r.typeName != errName {
				if !haveTyp {
					typ, haveTyp = reflect.TypeOf(e).String(), true
				}
				if r.typeName != typ {
					continue
				}
			}
			if r.messageContains != "" {
				if !haveMsg {
					msg, haveMsg = errorMessage(e), true
				}
				if !strings.Contains(msg, r.messageContains) {
					continue
				}
			}
			return true
		}
	}
	return false
}

// emptyConfigSnapshot stands in for a Config that was built by hand instead of
// by NewConfig, so its accessors keep returning zero values rather than panic.
var emptyConfigSnapshot = &configSnapshot{}

// load returns the currently published snapshot. Callers that must see a
// consistent set of options - a span, a single request - load it once and keep
// the returned pointer instead of calling load per field.
func (config *Config) load() *configSnapshot {
	if snapshot := config.snapshot.Load(); snapshot != nil {
		return snapshot
	}
	return emptyConfigSnapshot
}

// ConfigOption represents an option that can be passed to NewConfig.
type ConfigOption func(*Config)

// GetConfig returns the global agent's Config: the one passed to NewAgent, or,
// while no agent runs, the noop agent's Config, built from the registered
// defaults alone.
func GetConfig() *Config {
	return GetAgent().Config()
}

// Set stores the specified configuration item value.
// A value set here survives config file reloads. Setting a non-dynamic option
// updates the stored value only; the agent applies it after a restart.
// A value that does not convert to the option's type is rejected with a
// warning and the option keeps the value it already had.
func (config *Config) Set(cfgName string, value any) {
	config.mu.Lock()
	defer config.mu.Unlock()

	if v, ok := config.cfgMap[cfgName]; ok && config.setFinalValue(cfgName, v, value, cfgSrcAPI) {
		if !v.dynamic {
			Log("config").Warnf("config %s is not dynamic: the new value takes effect after restart", cfgName)
		}
		config.publish()
	}
}

// Int returns an integer value for the specified configuration item.
func (config *Config) Int(cfgName string) int {
	return valueAs[int](config.load().values[cfgName])
}

// Float returns a float value for the specified configuration item.
func (config *Config) Float(cfgName string) float64 {
	return valueAs[float64](config.load().values[cfgName])
}

// String returns a string value for the specified configuration item.
func (config *Config) String(cfgName string) string {
	return valueAs[string](config.load().values[cfgName])
}

// StringSlice returns a string slice value for the specified configuration item.
// The returned slice belongs to the published snapshot - copy it before writing.
// Its capacity is its length, so an append reallocates instead of writing into
// spare capacity another caller's append shares.
func (config *Config) StringSlice(cfgName string) []string {
	return slices.Clip(valueAs[[]string](config.load().values[cfgName]))
}

// Bool returns a boolean value for the specified configuration item.
func (config *Config) Bool(cfgName string) bool {
	return valueAs[bool](config.load().values[cfgName])
}

// stagedInt and stagedString read a value straight out of the cfgMap staging
// area, which holds every registered option. Only the snapshot build path may
// use them: they bypass the published snapshot, and the caller must hold
// config.mu.
func (config *Config) stagedInt(cfgName string) int {
	return valueAs[int](config.cfgMap[cfgName].value)
}

func (config *Config) stagedString(cfgName string) string {
	return valueAs[string](config.cfgMap[cfgName].value)
}

// NewConfig creates a Config populated with default settings, command line arguments,
// environment variables and the given config options.
// Config uses the following precedence order. Each item takes precedence over the item below it:
//  1. command line flag
//  2. environment variable
//  3. configuration file
//  4. ConfigOption
//  5. default
//
// configuration keys used in config files are case-insensitive.
// When a Config with a config file is not passed to NewAgent, the caller should
// call Close to stop its file watcher.
//
// example:
//
//	opts := []pinpoint.ConfigOption{
//	  pinpoint.WithAppName("GoTestApp"),
//	  pinpoint.WithServiceName("GoTestService"),
//	  pinpoint.WithConfigFile(os.Getenv("HOME") + "/tmp/pinpoint-config.yaml"),
//	}
//	cfg, err := pinpoint.NewConfig(opts...)
func NewConfig(opts ...ConfigOption) (*Config, error) {
	config := defaultConfig()
	if opts != nil {
		for _, fn := range opts {
			fn(config)
		}
		config.mu.Lock()
		// A ConfigOption is a startup default, whichever way it wrote its
		// value: the core options assign cfgMap directly, the plugin options
		// go through Set(), which stamps cfgSrcAPI and would make the file
		// unable to override them on a reload while an identical-looking
		// core option is overridden. Both end here as cfgSrcDefault; a Set()
		// after NewConfig keeps its precedence.
		for _, v := range config.cfgMap {
			if v.source == cfgSrcAPI {
				v.source = cfgSrcDefault
			}
		}
		config.normalizeCfgValues()
		config.mu.Unlock()
	}

	// What the options left is the base the file layers over; a reload that
	// finds a key gone from the file restores it (restage).
	for _, v := range config.cfgMap {
		v.baseValue = v.value
	}

	sources := &cfgSources{cmd: config.parseCmdArgs(), env: true}
	config.applyLogging(sources)

	var fileErr error
	sources.file, fileErr = config.loadConfigFile(sources)

	config.mu.Lock()

	sources.profile = config.loadProfile(sources)
	config.applyLogging(sources)
	config.restage(sources, true)

	if config.containerCheck {
		config.cfgMap[CfgIsContainerEnv].value = isContainerEnv()
	}
	config.publish()
	config.mu.Unlock()

	config.startConfigWatcher()
	// The Config is complete and usable either way: fileErr only says the
	// named file could not be read, see loadConfigFile.
	return config, fileErr
}

// applyLogging resolves Log.Level, Log.Output, Log.MaxSize and Log.MaxBackups
// from the sources read so far, in the precedence restage applies, and hands
// them to the logger before the rest of the load, so that the warnings the
// load emits - a value of the wrong type, an unsupported Sampling.Type - reach
// the configured output. The values come from the config file themselves, so
// this runs twice: with the command line and environment alone, then again
// once the file and profile are read. Nothing is staged here and type errors
// are left for restage (setFinalValue) to report; a value that does not
// convert is applied as the zero value and corrected by the next pass or by
// setup.
func (config *Config) applyLogging(sources *cfgSources) {
	resolve := func(name string) any {
		if value, _, ok := sources.lookup(name, config.cfgMap[name]); ok {
			return value
		}
		return config.cfgMap[name].value
	}
	logger.apply(valueAs[string](resolve(CfgLogLevel)), valueAs[string](resolve(CfgLogOutput)),
		valueAs[int](resolve(CfgLogMaxSize)), valueAs[int](resolve(CfgLogMaxBackups)))
}

func defaultConfig() *Config {
	config := new(Config)
	config.cfgMap = make(map[string]*cfgMapItem, 0)
	for k, v := range cfgBaseMap {
		c := *v
		config.cfgMap[k] = &c
	}

	config.containerCheck = true

	config.mu.Lock()
	defer config.mu.Unlock()
	config.normalizeCfgValues()
	config.publish()

	return config
}

// parseCmdArgs picks the agent's flags out of os.Args: the --pinpoint-*
// arguments in the --pinpoint-key=value form and, for flags that take a
// value, in the --pinpoint-key value form as well. Everything else is the
// application's. A value that starts with "-" needs the "=" form. The
// arguments are not removed from os.Args, so an application that parses its
// own flags with the standard flag package still sees them. Every value is
// kept as the string it was given; convertCfgValue types it like a value from
// any other source.
func (config *Config) parseCmdArgs() map[string]string {
	byFlag := make(map[string]*cfgMapItem, len(config.cfgMap))
	for _, v := range config.cfgMap {
		byFlag[v.cmdKey] = v
	}
	// os.Args is empty for a process exec'd with no argv at all, and [1:]
	// on it panics inside NewConfig.
	var args []string
	if len(os.Args) > 1 {
		args = os.Args[1:]
	}
	cmd := make(map[string]string)
	set := func(item *cfgMapItem, value string) {
		// A list flag given more than once accumulates, as a CSV flag does.
		if prev, ok := cmd[item.cmdKey]; ok && item.valueType == CfgStringSlice {
			value = prev + "," + value
		}
		cmd[item.cmdKey] = value
	}

	for i := 0; i < len(args); i++ {
		arg := args[i]
		if !strings.HasPrefix(arg, "--pinpoint-") {
			continue
		}
		name, value, hasValue := strings.Cut(strings.TrimPrefix(arg, "--"), "=")
		item := byFlag[name]
		if item == nil {
			continue // another agent version's flag, or a typo: ignored
		}
		switch {
		case hasValue:
			set(item, value)
		case item.valueType == CfgBool:
			set(item, "true")
		case i+1 < len(args) && !strings.HasPrefix(args[i+1], "-"):
			set(item, args[i+1])
			i++
		default:
			Log("config").Warnf("command line flag %s needs a value (%s=value or %s value), ignored", arg, arg, arg)
		}
	}
	return cmd
}

// loadConfigFile reads the config file, if one is named. A file that is not
// there is not an error: the file is optional, every example names one that
// may not exist, and the watcher applies its reloadable options once it
// appears. A file that is
// there and cannot be read - a syntax error, an unsupported extension - is
// returned as well as logged, so a caller that checks NewConfig's error sees
// its misconfiguration instead of running on defaults.
func (config *Config) loadConfigFile(sources *cfgSources) (*configFile, error) {
	item := config.cfgMap[CfgConfigFile]
	cfgFile := valueAs[string](item.value)
	if value, _, ok := sources.lookup(CfgConfigFile, item); ok {
		cfgFile = valueAs[string](value)
	}
	if cfgFile == "" {
		return newConfigFile(""), nil
	}

	f := newConfigFile(cfgFile)
	err := f.read()
	if errors.Is(err, fs.ErrNotExist) {
		// Info, not Error: the file is optional (see above), so a missing one
		// is a notice of which sources are in use, not a failure.
		Log("config").Infof("config file %s not found, using the other sources; once it appears, the config file watcher applies its reloadable options, the others at the next start", cfgFile)
		err = nil
	} else if err != nil {
		Log("config").Errorf("config file loading error: %v", err)
	}
	config.configFileCfg = f
	return f, err
}

// cfgSources are where an option's value comes from, in precedence order:
// the command line flags, the environment, the active profile of the config
// file, and the config file itself. A reload consults only the last two.
type cfgSources struct {
	cmd     map[string]string // parseCmdArgs, by flag name
	env     bool              // read the environment
	file    *configFile       // nil before the file is read
	profile *configFile       // nil without an active profile
}

// lookup returns the value of the option name (whose registry entry is item)
// from the highest-precedence source that sets it, and that source.
func (s *cfgSources) lookup(name string, item *cfgMapItem) (any, int, bool) {
	if v, ok := s.cmd[item.cmdKey]; ok {
		return v, cfgSrcCmd, true
	}
	if s.env {
		// An empty variable counts as unset, as it always did.
		if v, ok := os.LookupEnv(item.envKey); ok && v != "" {
			return v, cfgSrcEnv, true
		}
	}
	if s.profile != nil && s.profile.isSet(name) {
		return s.profile.get(name), cfgSrcProfile, true
	}
	if s.file != nil && s.file.isSet(name) {
		return s.file.get(name), cfgSrcFile, true
	}
	return nil, cfgSrcDefault, false
}

// configFile is a config file's contents flattened to lower-case dotted keys
// ("collector.host"), which is how every option is looked up: keys in the
// file are case-insensitive, and the active profile is the keys under
// "profile.<name>.".
type configFile struct {
	path   string
	values map[string]any
}

func newConfigFile(path string) *configFile {
	return &configFile{path: path, values: map[string]any{}}
}

// read (re)reads the file. The extension names the format: YAML (.yaml,
// .yml), JSON (.json) or properties (.properties, .props, .prop).
func (f *configFile) read() error {
	data, err := os.ReadFile(f.path)
	if err != nil {
		return err
	}
	var tree map[string]any
	switch ext := strings.ToLower(filepath.Ext(f.path)); ext {
	case ".yaml", ".yml":
		err = yaml.Unmarshal(data, &tree)
	case ".json":
		err = json.Unmarshal(data, &tree)
	case ".properties", ".props", ".prop":
		tree = parseProperties(data)
	default:
		return fmt.Errorf("config file %s: unsupported extension %q (yaml, yml, json, properties, props or prop)", f.path, ext)
	}
	if err != nil {
		return fmt.Errorf("config file %s: %w", f.path, err)
	}
	values := make(map[string]any)
	flattenConfig("", tree, values)
	f.values = values
	return nil
}

// flattenConfig copies tree into flat under dotted lower-case keys. A mapping
// is stored under its own key as well as flattened, so an option given a
// mapping where a scalar belongs reads the mapping and is rejected as a value
// of the wrong type rather than silently left unset.
func flattenConfig(prefix string, tree map[string]any, flat map[string]any) {
	for k, v := range tree {
		key := strings.ToLower(k)
		if prefix != "" {
			key = prefix + "." + key
		}
		flat[key] = v
		if sub, ok := v.(map[string]any); ok {
			flattenConfig(key, sub, flat)
		}
	}
}

// parseProperties reads key=value (or key: value) lines; a line starting with
// # or ! is a comment and a line with no separator is a key with an empty
// value. No escapes, continuations or ${} references: the agent's keys and
// values need none, and every value is a string that convertCfgValue types.
func parseProperties(data []byte) map[string]any {
	tree := make(map[string]any)
	for _, line := range strings.Split(string(data), "\n") {
		line = strings.TrimSpace(line)
		if line == "" || line[0] == '#' || line[0] == '!' {
			continue
		}
		key, value, _ := strings.Cut(line, "=")
		if i := strings.IndexByte(key, ':'); i >= 0 && !strings.Contains(line, "=") {
			key, value = line[:i], line[i+1:]
		}
		tree[strings.TrimSpace(key)] = strings.TrimSpace(value)
	}
	return tree
}

// isSet reports whether key holds a value; a key present with no value (an
// empty YAML entry) does not count, as it never did.
func (f *configFile) isSet(key string) bool {
	v, ok := f.values[strings.ToLower(key)]
	return ok && v != nil
}

func (f *configFile) get(key string) any {
	return f.values[strings.ToLower(key)]
}

// sub returns the keys under prefix with the prefix cut off, or nil when the
// file has none.
func (f *configFile) sub(prefix string) *configFile {
	prefix = strings.ToLower(prefix) + "."
	sub := newConfigFile(f.path)
	for k, v := range f.values {
		if strings.HasPrefix(k, prefix) {
			sub.values[strings.TrimPrefix(k, prefix)] = v
		}
	}
	if len(sub.values) == 0 {
		return nil
	}
	return sub
}

func (config *Config) loadProfile(sources *cfgSources) *configFile {
	item := config.cfgMap[CfgActiveProfile]
	profile := valueAs[string](item.value)
	// Resolve the selector with the same pinning and removed-key fallback as restage.
	if item.source <= cfgSrcProfile {
		if value, _, ok := sources.lookup(CfgActiveProfile, item); ok {
			profile = valueAs[string](value)
		} else if item.source != cfgSrcDefault {
			profile = valueAs[string](item.baseValue)
		}
	}
	if profile == "" {
		return nil
	}
	sub := sources.file.sub("profile." + profile)
	if sub == nil {
		Log("config").Warnf("config file doesn't have the profile: %s", profile)
	}
	return sub
}

// cfgTypeName names a value type for the log lines below.
func cfgTypeName(valueType int) string {
	switch valueType {
	case CfgInt:
		return "int"
	case CfgFloat:
		return "float"
	case CfgBool:
		return "bool"
	case CfgStringSlice:
		return "string slice"
	default:
		return "string"
	}
}

// convertCfgValue coerces a raw config value to the type its option was
// registered with. A value that does not convert is an error rather than the
// zero value, which keeps an invalid sampling rate from silently disabling
// tracing.
//
// A scalar converts through the text it is written as in a file or on the
// command line, so every source reads alike: an int is base 10 ("010" is
// ten), and a float converts to an int only when it holds one - how a JSON
// file spells every number - where int(f) would truncate a fraction or, past
// the int range, take a value that differs between CPUs.
func convertCfgValue(valueType int, value any) (any, error) {
	if valueType == CfgStringSlice {
		return toStringSlice(value)
	}
	s, err := scalarString(value)
	if err != nil {
		return nil, err
	}
	switch valueType {
	case CfgInt:
		return strconv.Atoi(s)
	case CfgFloat:
		// ParseFloat accepts NaN and Inf, which no float option means. NaN
		// passed every range check of Sampling.PercentRate - converting it
		// sampled nothing on arm64 and everything on amd64 - and, never equal
		// to itself, made every reload republish it as changed.
		f, err := strconv.ParseFloat(s, 64)
		if err == nil && (math.IsNaN(f) || math.IsInf(f, 0)) {
			return nil, fmt.Errorf("%s is not a finite number", s)
		}
		return f, err
	case CfgBool:
		return strconv.ParseBool(s)
	}
	return s, nil
}

// scalarString is a scalar config value as text; a float is written out in
// full rather than as 1e+06.
func scalarString(value any) (string, error) {
	switch v := value.(type) {
	case string:
		return v, nil
	case float64:
		return strconv.FormatFloat(v, 'f', -1, 64), nil
	case float32:
		return strconv.FormatFloat(float64(v), 'f', -1, 32), nil
	case bool, int, int8, int16, int32, int64, uint, uint8, uint16, uint32, uint64:
		return fmt.Sprint(v), nil
	}
	return "", fmt.Errorf("%#v of type %T is not a scalar", value, value)
}

// toStringSlice reads a string as a comma separated list, which is how a
// config file or an environment variable spells one. Any other value must be
// an actual sequence: a bare scalar where a list belongs - a list written
// without its dashes, say - is reported instead of passing as a one-entry
// list. An element that is not a scalar rejects the whole list.
func toStringSlice(value any) ([]string, error) {
	switch v := value.(type) {
	case []string:
		// Copied: Set and the ConfigOption functions hand in the caller's own
		// slice, and a later write to it changed the published snapshot while
		// what publish had derived from it - the ignore rules, the error mark
		// mask - stayed as they were.
		return slices.Clone(v), nil
	case string:
		return strings.Split(v, ","), nil
	}
	rv := reflect.ValueOf(value)
	if k := rv.Kind(); k != reflect.Slice && k != reflect.Array {
		return nil, fmt.Errorf("%#v of type %T is not a list", value, value)
	}
	var list []string
	for i := range rv.Len() {
		s, err := scalarString(rv.Index(i).Interface())
		if err != nil {
			return nil, fmt.Errorf("element %d: %w", i, err)
		}
		list = append(list, s)
	}
	return list, nil
}

// valueAs reads a config value as T. Values are converted to their option's
// type when they are staged, so this is a type assertion; anything else - an
// option read as a type it was not registered with - goes through
// convertCfgValue and reads as the zero value when it does not convert.
func valueAs[T int | float64 | bool | string | []string](value any) T {
	v, ok := value.(T)
	if ok {
		return v
	}
	valueType := CfgString
	switch any(v).(type) {
	case int:
		valueType = CfgInt
	case float64:
		valueType = CfgFloat
	case bool:
		valueType = CfgBool
	case []string:
		valueType = CfgStringSlice
	}
	if converted, err := convertCfgValue(valueType, value); err == nil {
		v, _ = converted.(T)
	}
	return v
}

// setFinalValue stages a value coming from a config file, a profile, an
// environment variable, a command line flag or Set.
//
// A value that does not convert to the option's registered type is dropped
// with a warning and the option keeps what it already had.
//
// The converted value is what gets stored, never the raw one, so an option
// holds its declared type whatever source it came from. That is what keeps the
// accessors off the silent zero-conversion path and what makes the DeepEqual
// in restage compare like with like across a reload.
func (config *Config) setFinalValue(cfgName string, item *cfgMapItem, value any, source int) bool {
	converted, err := convertCfgValue(item.valueType, value)
	if err != nil {
		Log("config").Warnf("%s = %v is not a valid %s, keeping %v",
			cfgName, value, cfgTypeName(item.valueType), item.value)
		return false
	}

	item.value = converted
	item.source = source
	if cfgName == CfgIsContainerEnv {
		config.containerCheck = false
	}
	return true
}

// normalizeCfgValues converts the staged values that were written into the
// cfgMap directly - the registered defaults and whatever the ConfigOption
// functions stored - to their registered type, so that every source reaches
// publish with the same representation of an option. Without it a default of
// int 100 on a float option, or the float32 WithSamplingPercentRate stores,
// would differ from the float64 a config file yields and report a reload as a
// change of a value that did not change.
//
// A value that does not convert falls back to the registered default: these
// come from the agent's own code, not from a user's config, so a failure here
// is a caller bug rather than a typo, but it must not leave a wrong-typed
// value staged either. The caller must hold config.mu.
func (config *Config) normalizeCfgValues() {
	for _, k := range slices.Sorted(maps.Keys(config.cfgMap)) {
		v := config.cfgMap[k]
		converted, err := convertCfgValue(v.valueType, v.value)
		if err != nil {
			Log("config").Warnf("%s = %v is not a valid %s, keeping %v",
				k, v.value, cfgTypeName(v.valueType), v.defaultValue)
			converted, _ = convertCfgValue(v.valueType, v.defaultValue)
		}
		v.value = converted
	}
}

// checkNameAndID resolves the agent self-identification (ObjectName) according
// to the configured version (Uid.Version: v1/v3/v4) and writes the resolved
// values back into config so accessors stay consistent. Missing required fields
// (applicationName for all versions; serviceName for v4) return an error that
// aborts agent startup.
func (config *Config) checkNameAndID() error {
	objName, err := resolveObjectName(config)
	if err != nil {
		return err
	}
	config.mu.Lock()
	defer config.mu.Unlock()

	config.objName = objName
	config.setResolvedIdentity(objName)
	config.publish()
	return nil
}

// setResolvedIdentity writes the resolved identity - trimmed, with the agent
// name fallback, and the v4-only values empty for v1/v3 - over the configured
// one. ReloadConfig does the same to its candidate, so that both sides of its
// comparison hold resolved values. The caller must hold config.mu.
func (config *Config) setResolvedIdentity(o *objectName) {
	config.cfgMap[CfgAppName].value = o.applicationName
	config.cfgMap[CfgAgentName].value = o.agentName
	config.cfgMap[CfgServiceName].value = o.serviceName
	config.cfgMap[CfgApiKey].value = o.apiKey
}

var samplingOpts = []string{
	CfgSamplingType, CfgSamplingCounterRate, CfgSamplingPercentRate,
	CfgSamplingNewThroughput, CfgSamplingContinueThroughput,
}

// defaultIfOutOfRange restores the key's registered default when the staged
// value falls outside [min, max], logging a warning. Clamping to the nearest
// bound would turn
// a typo like Span.QueueSize: 0 into a queue of 1 and drop virtually every
// span.
func (config *Config) defaultIfOutOfRange(name string, min, max int) {
	v := config.stagedInt(name)
	if v < min || v > max {
		def := config.cfgMap[name].defaultValue
		Log("config").Warnf("%s = %d is out of range [%d, %d], using default %v", name, v, min, max, def)
		config.cfgMap[name].value = def
	}
}

// unlimitedOrAtLeast stages a limit the snapshot holds as int32: -1 means
// unlimited, and so does a value above MaxInt32, where converting it wrapped
// to 0 or below and dropped every event. A value under min is raised to min.
func (config *Config) unlimitedOrAtLeast(name string, min int) {
	v := config.stagedInt(name)
	if v == -1 || v > math.MaxInt32 {
		v = math.MaxInt32
	} else if v < min {
		v = min
	}
	config.cfgMap[name].value = v
}

// zeroIfNegative normalizes a negative value to 0 on options where 0 already
// carries the meaning: the feature off, or a throughput unlimited. A negative
// value has always behaved like 0 here, so storing 0 keeps the published value
// equal to the effective one, and the warning makes the coercion visible to an
// operator who meant to turn the feature on.
func (config *Config) zeroIfNegative(name string) {
	if v := config.stagedInt(name); v < 0 {
		Log("config").Warnf("%s = %d is negative, using 0", name, v)
		config.cfgMap[name].value = 0
	}
}

// defaultIfAbove restores the key's registered default when the staged value
// exceeds max, logging a warning. Every lower value keeps the meaning the
// option gives it, 0 or a negative "off" included.
func (config *Config) defaultIfAbove(name string, max int64) {
	if v := config.stagedInt(name); int64(v) > max {
		def := config.cfgMap[name].defaultValue
		Log("config").Warnf("%s = %d is above the maximum %d, using default %v", name, v, max, def)
		config.cfgMap[name].value = def
	}
}

// publish normalizes the staged cfgMap values and installs the result as a new
// snapshot with a single atomic store. Everything derived from the config is
// built here so that one store makes the whole generation visible at once.
// The caller must hold config.mu.
func (config *Config) publish() {
	config.publishFrom(config.load())
}

// publishFrom is publish with prev as the generation the derived components -
// the sampler, the exception limiter, the error mark mask - are carried over
// from when the options behind them did not change. That is the published
// snapshot, or ReloadConfig's candidate: its components were built, and
// warned about, from the very values being published, so building them again
// here logged every warning of a reload twice. The caller must hold config.mu.
func (config *Config) publishFrom(prev *configSnapshot) {
	// The normalized type is stored, not just used here: newTraceSampler and
	// the rest compare the published value against samplingTypeCounter, so
	// uppercasing a local copy alone would route "counter" - and the COUNTING
	// alias - to the percent sampler.
	sampleType := strings.ToUpper(strings.TrimSpace(config.stagedString(CfgSamplingType)))
	if sampleType == samplingTypeCounting {
		sampleType = samplingTypeCounter
	}
	if sampleType != samplingTypeCounter && sampleType != samplingTypePercent {
		// Only the type falls back, never the rate. Overwriting the rate with 0
		// made rateSampler drop every trace, so a typo in this dynamic key -
		// including on a reload - switched tracing off with nothing in the log
		// to say so. The rate keeps its value, whose default of 1 samples
		// everything.
		Log("config").Warnf("%s = %q is not supported, using %s with %s = %d",
			CfgSamplingType, config.stagedString(CfgSamplingType), samplingTypeCounter,
			CfgSamplingCounterRate, config.stagedInt(CfgSamplingCounterRate))
		sampleType = samplingTypeCounter
	}
	config.cfgMap[CfgSamplingType].value = sampleType

	// As in the Java agent, a blank or unknown value is gzip: compression is
	// an optimization a typo must neither disable nor turn into an error.
	compression := strings.ToLower(strings.TrimSpace(config.stagedString(CfgCollectorGrpcCompression)))
	if compression == "" {
		compression = compressionGzip
	} else if compression != compressionGzip && compression != compressionNone {
		Log("config").Warnf("%s = %q is not one of gzip or none, using gzip",
			CfgCollectorGrpcCompression, config.stagedString(CfgCollectorGrpcCompression))
		compression = compressionGzip
	}
	config.cfgMap[CfgCollectorGrpcCompression].value = compression

	// A service type code is a short in the Java agent and the collector. The
	// agent sends it as int32 but writes the Pinpoint-pAppType header from the
	// full int, so a wider value told the collector one type and the callee
	// another.
	config.defaultIfOutOfRange(CfgAppType, math.MinInt16, math.MaxInt16)

	// Only the documented levels pass, warn also spelled warning.
	// logrus.ParseLevel also accepts fatal and panic, which would silence warn
	// and error while looking like a valid setting. An unknown level keeps the
	// level already published, or the default on the first publish. Logged at
	// Error, not Warn, because the level being kept may well be error: at Warn
	// the one line explaining the rejected value would be the one line the
	// operator cannot see.
	level := config.stagedString(CfgLogLevel)
	if lvl, err := logrus.ParseLevel(level); err != nil || lvl < logrus.ErrorLevel {
		current, ok := config.load().values[CfgLogLevel]
		if !ok {
			current = config.cfgMap[CfgLogLevel].defaultValue
		}
		Log("config").Errorf("%s = %q is not one of trace, debug, info, warn or error, keeping %v",
			CfgLogLevel, level, current)
		config.cfgMap[CfgLogLevel].value = current
	}

	// Both branches warn so an invalid value cannot silently change bind-value
	// recording. A negative size is published as 0 with SQL.TraceBindValue off,
	// in the published values only (see below), and stays staged as it is:
	// written into cfgMap, the false outlived the bad size, since a reload or
	// Set that fixed the size did not touch the other option, and a 0 staged
	// for the size turned tracing back on at the next publish that did not
	// stage it again - a Set of another key, NewAgent's identity publish. Left
	// negative, it also reads as unchanged to a reload of the same file, and it
	// is warned about when it appears, not on every publish.
	maxBind := config.stagedInt(CfgSQLMaxBindValueSize)
	if maxBind > maxSqlBindValueSize {
		Log("config").Warnf("%s = %d is out of range, using %d",
			CfgSQLMaxBindValueSize, maxBind, maxSqlBindValueSize)
		config.cfgMap[CfgSQLMaxBindValueSize].value = maxSqlBindValueSize
	} else if maxBind < 0 && (prev == nil || prev.negativeMaxBind != maxBind) {
		Log("config").Warnf("%s = %d is negative, using 0 and turning %s off",
			CfgSQLMaxBindValueSize, maxBind, CfgSQLTraceBindValue)
	}

	// Non-dynamic, like SQL.CacheSize: the agent reads it once at startup.
	// Only -1 means unlimited, as for Span.MaxCallStackDepth: every SQL up to
	// maxSqlSize (64 KiB) is memoized. Any other negative value recovers the
	// default.
	if limit := config.stagedInt(CfgSQLCacheLengthLimit); limit == -1 {
		config.cfgMap[CfgSQLCacheLengthLimit].value = math.MaxInt32
	} else if limit < 0 {
		Log("config").Warnf("%s = %d is out of range, using default %d (only -1 means unlimited)",
			CfgSQLCacheLengthLimit, limit, defaultSqlCacheLengthLimit)
		config.cfgMap[CfgSQLCacheLengthLimit].value = defaultSqlCacheLengthLimit
	}
	config.zeroIfNegative(CfgSQLErrorCount)
	// 0 stays 0 and never expires an entry, so the range starts there. Negative
	// values are invalid rather than another spelling of no expiry.
	config.defaultIfOutOfRange(CfgSQLCacheExpireHours, 0, maxSqlCacheExpireHours)

	// Dynamic, and a span holds up to a chunk's worth of span events before it
	// cuts a chunk (only the preallocation is capped, see eventChunkCap), so
	// the upper bound is the typo guard the queues use.
	config.defaultIfOutOfRange(CfgSpanEventChunkSize, 1, maxQueueSize)

	// Dynamic key, and unlike the queues below a bad value here loses data
	// rather than panicking: with a limit of 0 or less, len(snapshot.urlMap) is
	// already at it before the first url, so every url stat entry is dropped.
	// The lower bound is therefore 1; the upper bound is maxQueueSize, the typo
	// guard the queues use - the map grows lazily so a large limit costs
	// nothing up front, but a map of that many distinct urls is a runaway
	// pattern set, not a capacity anyone configures.
	config.defaultIfOutOfRange(CfgHttpUrlStatLimitSize, 1, maxQueueSize)

	// These non-dynamic keys are range checked here, not in NewConfig, because
	// the exported Set() also republishes: a non-positive Stat.CollectInterval
	// panics time.NewTicker and a non-positive Stat.BatchCount panics the stat
	// worker's batch indexing, killing the host process. The upper bounds stop
	// a typo (queue 1e9) from allocating a huge channel buffer or stalling the
	// stat collector. An out-of-range value falls back to the default, the same
	// rule the dynamic keys above follow.
	config.defaultIfOutOfRange(CfgSpanQueueSize, 1, maxQueueSize)
	config.defaultIfOutOfRange(CfgTraceIdVersion, 1, traceIdV2)
	config.defaultIfOutOfRange(CfgHttpUrlStatQueueSize, 1, maxQueueSize)
	// Non-dynamic: the SQL caches are built once in NewAgent, and resizing
	// them mid-run would orphan ids that in-flight spans already reference.
	config.defaultIfOutOfRange(CfgSQLCacheSize, 1, maxSqlCacheSize)
	config.defaultIfOutOfRange(CfgStatCollectInterval, minStatCollectInterval, maxStatCollectInterval)
	config.defaultIfOutOfRange(CfgStatBatchCount, 1, maxStatBatchCount)
	config.defaultIfOutOfRange(CfgStatQueueSize, 1, maxQueueSize)
	config.defaultIfOutOfRange(CfgCollectorGrpcSenderQueueSize, 1, maxQueueSize)
	config.defaultIfOutOfRange(CfgCollectorGrpcSpanBatchSize, 1, maxQueueSize)
	config.defaultIfOutOfRange(CfgCollectorGrpcSpanBatchFlushInterval, 1, math.MaxInt32)
	config.defaultIfOutOfRange(CfgCollectorGrpcSpanBatchCollectDeadline, 1, math.MaxInt32)
	config.defaultIfOutOfRange(CfgCollectorGrpcSpanBatchMaxConcurrentRequests, 1, math.MaxInt32)
	config.defaultIfOutOfRange(CfgCollectorAgentInfoSendRetryInterval, 1, math.MaxInt32)
	config.defaultIfOutOfRange(CfgCollectorAgentInfoMaxTryPerAttempt, 1, math.MaxInt32)
	// The gRPC sizes and keepalive times: a 0 or negative message size fails
	// every send with ResourceExhausted, and a negative keepalive timeout
	// drops the connection after every ping, so a value out of range recovers
	// the default like the queue sizes above.
	config.defaultIfOutOfRange(CfgCollectorGrpcKeepAliveTime, 1, math.MaxInt32)
	config.defaultIfOutOfRange(CfgCollectorGrpcKeepAliveTimeout, 1, math.MaxInt32)
	config.defaultIfOutOfRange(CfgCollectorGrpcMaxSendMessageSize, 1, math.MaxInt32)
	config.defaultIfOutOfRange(CfgCollectorGrpcMaxReceiveMessageSize, 1, math.MaxInt32)
	config.defaultIfOutOfRange(CfgCollectorGrpcFlowControlWindow, 1, math.MaxInt32)
	config.defaultIfOutOfRange(CfgCollectorGrpcWriteBufferSize, 0, math.MaxInt32)
	config.defaultIfOutOfRange(CfgCollectorGrpcMaxHeaderListSize, 1, math.MaxInt32)
	// A negative max age or idle timeout means the same as the default, 0:
	// renewal or idling off.
	config.zeroIfNegative(CfgCollectorGrpcConnectionMaxAge)
	config.zeroIfNegative(CfgCollectorGrpcStreamMaxAge)
	config.zeroIfNegative(CfgCollectorGrpcIdleTimeout)
	// A "never" spelled as a huge number overflowed ms * time.Millisecond: an
	// IdleTimeout of MaxInt64 wrapped to -1ms, which grpc-go's idle timer
	// refires at once for as long as a stream is open, and the max ages and
	// the refresh cycle turned off or shrank to microseconds.
	config.defaultIfAbove(CfgCollectorGrpcConnectionMaxAge, maxDurationOptionMs)
	config.defaultIfAbove(CfgCollectorGrpcStreamMaxAge, maxDurationOptionMs)
	config.defaultIfAbove(CfgCollectorGrpcIdleTimeout, maxDurationOptionMs)
	config.defaultIfAbove(CfgCollectorAgentInfoRefreshInterval, maxDurationOptionMs)
	config.unlimitedOrAtLeast(CfgSpanMaxCallStackDepth, minEventDepth)
	config.unlimitedOrAtLeast(CfgSpanMaxCallStackSequence, minEventSequence)

	config.defaultIfOutOfRange(CfgLogMaxSize, 1, math.MaxInt32)
	// Log.MaxBackups below 1 recovers the default: 0 means "keep every backup"
	// to lumberjack, which can fill the disk, where an operator who writes it
	// more likely means "keep none".
	config.defaultIfOutOfRange(CfgLogMaxBackups, 1, math.MaxInt32)

	// Dynamic key, so both bounds must be enforced on every publish: a reload
	// can otherwise inject a value that makes traceCallStack's allocation panic
	// or exhaust the process memory on an application request goroutine.
	errorDepth := config.stagedInt(CfgErrorCallStackDepth)
	if errorDepth < 1 {
		errorDepth = defaultErrorCallStackDepth
	} else if errorDepth > maxErrorCallStackDepth {
		errorDepth = maxErrorCallStackDepth
	}
	config.cfgMap[CfgErrorCallStackDepth].value = errorDepth

	// Error.MaxChainDepth of 0 or less, or above maxCauserDepth, is the
	// maxCauserDepth ceiling (the default): the cause walk runs on a request
	// goroutine over an arbitrary user Cause() implementation and must stay
	// bounded whatever the config asks for.
	chainDepth := config.stagedInt(CfgErrorMaxChainDepth)
	if chainDepth < 1 || chainDepth > maxCauserDepth {
		chainDepth = defaultErrorMaxChainDepth
	}
	config.cfgMap[CfgErrorMaxChainDepth].value = chainDepth
	config.zeroIfNegative(CfgErrorNewThroughput)

	values := make(map[string]any, len(config.cfgMap))
	for k, v := range config.cfgMap {
		values[k] = v.value
	}
	if maxBind < 0 {
		values[CfgSQLMaxBindValueSize] = 0
		values[CfgSQLTraceBindValue] = false
	}

	snapshot := &configSnapshot{
		values:               values,
		collectUrlStat:       valueAs[bool](values[CfgHttpUrlStatEnable]),
		urlStatLimitSize:     valueAs[int](values[CfgHttpUrlStatLimitSize]),
		urlStatWithMethod:    valueAs[bool](values[CfgHttpUrlStatWithMethod]),
		sqlTraceBindValue:    valueAs[bool](values[CfgSQLTraceBindValue]),
		sqlMaxBindValueSize:  valueAs[int](values[CfgSQLMaxBindValueSize]),
		negativeMaxBind:      min(maxBind, 0),
		sqlTraceCommit:       valueAs[bool](values[CfgSQLTraceCommit]),
		sqlTraceRollback:     valueAs[bool](values[CfgSQLTraceRollback]),
		sqlTraceQueryStat:    valueAs[bool](values[CfgSQLTraceQueryStat]),
		sqlEnableRawSqlCache: valueAs[bool](values[CfgSQLEnableRawSqlCache]),
		sqlErrorCount:        valueAs[int](values[CfgSQLErrorCount]),
		spanEventChunkSize:   valueAs[int](values[CfgSpanEventChunkSize]),
		spanMaxEventDepth:    int32(valueAs[int](values[CfgSpanMaxCallStackDepth])),
		spanMaxEventSequence: int32(valueAs[int](values[CfgSpanMaxCallStackSequence])),
		errorTraceCallStack:  valueAs[bool](values[CfgErrorTraceCallStack]),
		errorCallStackDepth:  valueAs[int](values[CfgErrorCallStackDepth]),
		errorIgnoreRules:     parseIgnoreErrorRules(valueAs[[]string](values[CfgSpanIgnoreErrors])),
		errorMaxChainDepth:   valueAs[int](values[CfgErrorMaxChainDepth]),
		errorMarkMask:        newErrorMarkMask(prev, values),
	}
	snapshot.sampler = newTraceSampler(prev, values)
	snapshot.newExceptionLimiter = newExceptionLimiter(prev, values)

	config.snapshot.Store(snapshot)
}

// newErrorMarkMask resolves Span.ErrorMark and Span.ErrorMarkExclude, carrying
// the previous mask over when neither changed: the parse warns about every
// unknown category, and a reload of unrelated options should not repeat a
// warning the operator has already seen. A zero previous mask is a snapshot
// built by hand (see configSnapshot.errorMarkMask), never carried over.
func newErrorMarkMask(prev *configSnapshot, values map[string]any) ErrorCategory {
	if prev != nil && prev.errorMarkMask != 0 &&
		sameValues(prev.values, values, []string{CfgSpanErrorMark, CfgSpanErrorMarkExclude}) {
		return prev.errorMarkMask
	}
	return parseErrorMarkMask(valueAs[[]string](values[CfgSpanErrorMark]),
		valueAs[[]string](values[CfgSpanErrorMarkExclude]))
}

// newTraceSampler carries the previous sampler over when no sampling option
// changed, so an unrelated reload does not reset the throughput limiter's
// counters.
func newTraceSampler(prev *configSnapshot, values map[string]any) *traceSampler {
	if prev != nil && prev.sampler != nil && sameValues(prev.values, values, samplingOpts) {
		return prev.sampler
	}

	var baseSampler sampler
	if valueAs[string](values[CfgSamplingType]) == samplingTypeCounter {
		baseSampler = newRateSampler(valueAs[int](values[CfgSamplingCounterRate]))
	} else {
		baseSampler = newPercentSampler(valueAs[float64](values[CfgSamplingPercentRate]))
	}

	return buildTraceSampler(baseSampler, valueAs[int](values[CfgSamplingNewThroughput]),
		valueAs[int](values[CfgSamplingContinueThroughput]))
}

// newExceptionLimiter builds the rate limiter on new exception chain ids, nil
// for an Error.NewThroughput of 0 or less, which means unlimited. Like
// newTraceSampler it carries the previous limiter over when the option did
// not change, so an unrelated reload does not refill the token bucket.
func newExceptionLimiter(prev *configSnapshot, values map[string]any) *rate.Limiter {
	if prev != nil && sameValues(prev.values, values, []string{CfgErrorNewThroughput}) {
		return prev.newExceptionLimiter
	}

	return newTokenBucket(valueAs[int](values[CfgErrorNewThroughput]))
}

// sameValues compares config values with DeepEqual: a value can be a slice
// (CfgStringSlice options), and == panics on those.
func sameValues(a, b map[string]any, keys []string) bool {
	for _, k := range keys {
		if !reflect.DeepEqual(a[k], b[k]) {
			return false
		}
	}
	return true
}

type reloadCallback struct {
	cfgNames []string
	callback func()
}

// AddReloadCallback registers callback to run after a config file reload or a
// ReloadConfig call that changed one of optNames. On the noop agent's Config,
// which nothing reloads, it does nothing.
func (config *Config) AddReloadCallback(optNames []string, callback func()) {
	config.mu.Lock()
	defer config.mu.Unlock()

	if config.static {
		return
	}
	config.callback = append(config.callback, reloadCallback{slices.Clone(optNames), callback})
}

func (config *Config) reloadConfig(f *configFile) {
	callback, changed, err := config.publishFile(f)
	if err != nil {
		Log("config").Errorf("config file reloading error: %v", err)
		return
	}
	// Callbacks read the config they were just given a new generation of, and
	// may register further callbacks, so they run off a copy with the lock
	// released.
	for _, cb := range callback {
		cb.do(changed)
	}
}

// publishFile re-reads f and publishes the dynamic options it changed, under
// config.mu, and returns the callbacks to run with the options that changed.
// The lock is released by defer, as in stageYAML: a panic here is recovered by
// the config file poller, or by the caller of NewAgent, and one that left the
// lock held blocked every later Set, AddReloadCallback and reload for good.
func (config *Config) publishFile(f *configFile) ([]reloadCallback, map[string]bool, error) {
	config.mu.Lock()
	defer config.mu.Unlock()

	if err := f.read(); err != nil {
		return nil, nil, err
	}

	sources := &cfgSources{file: f}
	sources.profile = config.loadProfile(sources)
	// Changed means a changed published value. Staged values are compared as
	// a source spells them against what the last publish normalized, so a
	// value the publish rewrites - a lowercase Sampling.Type, an out-of-range
	// Log.MaxBackups - read as changed on every reload of an unchanged file.
	before := config.load().values
	config.restage(sources, false)
	config.publish()
	changed := make(map[string]bool)
	for k, v := range config.load().values {
		if !reflect.DeepEqual(before[k], v) {
			changed[k] = true
		}
	}
	return slices.Clone(config.callback), changed, nil
}

// restage re-reads the dynamic options and ActiveProfile from sources. With
// all, it re-reads every option, for NewConfig's first load and ReloadConfig's
// private candidate. An option whose value came from the command line, the
// environment or Set() is left alone; one the sources no longer set goes back
// to its base value. The caller must hold config.mu.
func (config *Config) restage(sources *cfgSources, all bool) {
	for _, k := range slices.Sorted(maps.Keys(config.cfgMap)) {
		v := config.cfgMap[k]
		if !v.dynamic && k != CfgActiveProfile && !all {
			continue
		}
		if v.source > cfgSrcProfile {
			Log("config").Debugf("config %s keeps its command line, environment or Set() value across reload", k)
			continue
		}

		if value, source, ok := sources.lookup(k, v); ok {
			config.setFinalValue(k, v, value, source)
		} else if v.source != cfgSrcDefault {
			// The file set this key and no longer does: back to the value it
			// had before the file, the ConfigOption's or the default. Keeping
			// the file's last value left a deleted key in force until restart.
			v.value, v.source = v.baseValue, cfgSrcDefault
		}
	}
}

// do runs the callback when one of its options changed, isolated from the
// config watcher: a panic in any goroutine normally terminates the host
// process, and recovering here also lets reloadConfig continue with the
// remaining callbacks.
func (cb reloadCallback) do(changed map[string]bool) {
	if !slices.ContainsFunc(cb.cfgNames, func(k string) bool { return changed[k] }) {
		return
	}
	defer func() {
		if e := recover(); e != nil {
			Log("config").Errorf("config reload callback panic (%v): %v\n%s", cb.cfgNames, e, debug.Stack())
		}
	}()
	cb.callback()
}

// isContainerEnv reports Docker's /.dockerenv, or anything but its absence,
// or a Kubernetes service host in the environment.
func isContainerEnv() bool {
	_, err := os.Stat("/.dockerenv")
	return !errors.Is(err, fs.ErrNotExist) || os.Getenv("KUBERNETES_SERVICE_HOST") != ""
}

func (config *Config) printConfigString() {
	values := config.load().values

	for _, k := range slices.Sorted(maps.Keys(values)) {
		if k == CfgApiKey {
			if values[k] == "" {
				Log("config").Infof("%s = (empty)", k)
			} else {
				Log("config").Infof("%s = ****", k)
			}
			continue
		}
		Log("config").Infof("%s = %v", k, values[k])
	}
}
