/*
 * CHF Configuration Factory
 */

package factory

import (
	"errors"
	"fmt"
	"os"
	"strconv"
	"sync"
	"time"

	"github.com/asaskevich/govalidator"
	"github.com/google/uuid"

	"github.com/free5gc/chf/internal/logger"
	"github.com/free5gc/util/nfheartbeat"
)

const (
	ChfDefaultTLSKeyLogPath          = "./log/chfsslkey.log"
	ChfDefaultTLSPemPath             = "./cert/chf.pem"
	ChfDefaultTLSKeyPath             = "./cert/chf.key"
	ChfDefaultConfigPath             = "./config/chfcfg.yaml"
	ChfDefaultNfInstanceIdEnvVar     = "CHF_NF_INSTANCE_ID"
	ChfSbiDefaultIPv4                = "127.0.0.113"
	ChfSbiDefaultPort                = 8000
	ChfSbiDefaultScheme              = "https"
	ChfMetricsDefaultEnabled         = false
	ChfMetricsDefaultPort            = 9091
	ChfMetricsDefaultScheme          = "https"
	ChfMetricsDefaultNamespace       = "free5gc"
	ChfDefaultNrfUri                 = "https://127.0.0.10:8000"
	CgfDefaultCdrFilePath            = "/tmp"
	CgfDefaultFtpUser                = "admin"
	CgfDefaultFtpPassword            = "free5gc"
	ConvergedChargingApiVersion      = "v3"
	OfflineOnlyChargingApiVersion    = "v1"
	SpendingLimitControlApiVersion   = "v1"
	ConvergedChargingResUriPrefix    = "/nchf-convergedcharging/" + ConvergedChargingApiVersion
	OfflineOnlyChargingResUriPrefix  = "/nchf-offlineonlycharging/" + OfflineOnlyChargingApiVersion
	SpendingLimitControlResUriPrefix = "/nchf-spendinglimitcontrol/" + SpendingLimitControlApiVersion
)

type Config struct {
	Info          *Info          `yaml:"info" valid:"required"`
	Configuration *Configuration `yaml:"configuration" valid:"required"`
	Logger        *Logger        `yaml:"logger" valid:"required"`
	sync.RWMutex
}

func (c *Config) Validate() (bool, error) {
	govalidator.TagMap["scheme"] = func(str string) bool {
		return str == "https" || str == "http"
	}

	if configuration := c.Configuration; configuration != nil {
		if result, err := configuration.validate(); err != nil {
			return result, err
		}
	}

	result, err := govalidator.ValidateStruct(c)
	return result, appendInvalid(err)
}

type Info struct {
	Version     string `yaml:"version,omitempty" valid:"required,in(1.0.3)"`
	Description string `yaml:"description,omitempty" valid:"-"`
}

type Configuration struct {
	ReadIdleTimeout     *time.Duration `yaml:"readIdleTimeout,omitempty" valid:"optional"`
	PingTimeout         *time.Duration `yaml:"pingTimeout,omitempty" valid:"optional"`
	IdleTimeout         *time.Duration `yaml:"idleTimeout,omitempty" valid:"optional"`
	ChfName             string         `yaml:"chfName,omitempty" valid:"required, type(string)"`
	NfInstanceId        string         `yaml:"nfInstanceId,omitempty" valid:"optional,uuidv4"`
	Sbi                 *Sbi           `yaml:"sbi,omitempty" valid:"required"`
	Metrics             *Metrics       `yaml:"metrics,omitempty" valid:"optional"`
	ServiceNameList     []string       `yaml:"serviceNameList,omitempty" valid:"required"`
	NrfUri              string         `yaml:"nrfUri,omitempty" valid:"required, url"`
	NrfCertPem          string         `yaml:"nrfCertPem,omitempty" valid:"optional"`
	Mongodb             *Mongodb       `yaml:"mongodb" valid:"required"`
	VolumeLimit         int32          `yaml:"volumeLimit,omitempty" valid:"optional"`
	VolumeLimitPDU      int32          `yaml:"volumeLimitPDU,omitempty" valid:"optional"`
	ReserveQuotaRatio   int32          `yaml:"reserveQuotaRatio,omitempty" valid:"optional"`
	VolumeThresholdRate float32        `yaml:"volumeThresholdRate,omitempty" valid:"optional"`
	QuotaValidityTime   int32          `yaml:"quotaValidityTime,omitempty" valid:"optional"`
	// How long an invocation with an uncertain account result stays resumable
	// by a retransmission with the same sequence number; afterwards its CDR is
	// closed as an abnormal release. It MUST be smaller than the SMF's charging
	// retry budget (default 70s), during which the SMF keeps retransmitting the
	// same request after 5xx/503. Omitted/zero uses 60s.
	// Write a duration with its unit (for example 60s): a bare number is
	// nanoseconds and is rejected by the 10s lower bound.
	ChargingRetryRetention time.Duration `yaml:"chargingRetryRetention,omitempty" valid:"optional"`
	// AccountResultCapacity bounds the ABMF results retained for retries.
	// Omitted/zero uses 16384. When full, account operations are refused with
	// Diameter TOO_BUSY and the CHF answers 503 NF_CONGESTION.
	AccountResultCapacity int       `yaml:"accountResultCapacity,omitempty" valid:"optional"`
	RfDiameter            *Diameter `yaml:"rfDiameter,omitempty" valid:"required"`
	AbmfDiameter          *Diameter `yaml:"abmfDiameter,omitempty" valid:"required"`
	Cgf                   *Cgf      `yaml:"cgf,omitempty" valid:"required"`
	// NfHeartBeatTimer is the fallback heartbeat interval in seconds, from 1 to
	// 3600 as the NRF accepts. The interval the NRF assigns always wins.
	NfHeartBeatTimer int32 `yaml:"nfHeartBeatTimer,omitempty" valid:"optional,range(1|3600)"`
}

type Logger struct {
	Enable       bool   `yaml:"enable" valid:"type(bool)"`
	Level        string `yaml:"level" valid:"required,in(trace|debug|info|warn|error|fatal|panic)"`
	ReportCaller bool   `yaml:"reportCaller" valid:"type(bool)"`
}

// Bounds of chargingRetryRetention; zero selects the default.
const (
	MinChargingRetryRetention = 10 * time.Second
	MaxChargingRetryRetention = 10 * time.Minute
)

func (c *Configuration) validate() (bool, error) {
	if c.NfInstanceId == "" {
		c.NfInstanceId = uuid.New().String()
	}

	if retention := c.ChargingRetryRetention; retention != 0 &&
		(retention < MinChargingRetryRetention || retention >= MaxChargingRetryRetention) {
		return false, fmt.Errorf("chargingRetryRetention %s must be at least %s and less than %s; "+
			"write a duration with its unit, such as 60s", retention, MinChargingRetryRetention,
			MaxChargingRetryRetention)
	}
	if c.AccountResultCapacity < 0 {
		return false, fmt.Errorf("accountResultCapacity must not be negative")
	}

	if sbi := c.Sbi; sbi != nil {
		if result, err := sbi.validate(); err != nil {
			return result, err
		}
	}

	if c.Metrics != nil {
		if _, err := c.Metrics.validate(); err != nil {
			return false, err
		}

		if c.Sbi != nil && c.Metrics.Port == c.Sbi.Port && c.Sbi.BindingIPv4 == c.Metrics.BindingIPv4 {
			var errs govalidator.Errors
			err := fmt.Errorf("sbi and metrics bindings IPv4: %s and port: %d cannot be the same, "+
				"please provide at least another port for the metrics", c.Sbi.BindingIPv4, c.Sbi.Port)
			errs = append(errs, err)
			return false, error(errs)
		}
	}

	for index, serviceName := range c.ServiceNameList {
		switch serviceName {
		case "nchf-convergedcharging":
		case "nchf-offlineonlycharging":
		case "nchf-spendinglimitcontrol":
		default:
			err := errors.New("Invalid serviceNameList[" + strconv.Itoa(index) + "]: " +
				serviceName + ", should be nchf-convergedcharging.")
			return false, err
		}
	}

	if c.Cgf != nil {
		if err := c.Cgf.validateFtpCredentials(); err != nil {
			return false, err
		}
	}

	result, err := govalidator.ValidateStruct(c)
	return result, appendInvalid(err)
}

type Service struct {
	ServiceName string `yaml:"serviceName" valid:"required, service"`
	SuppFeat    string `yaml:"suppFeat,omitempty" valid:"-"`
}

type Diameter struct {
	Protocol string `yaml:"protocol" valid:"required"`
	HostIPv4 string `yaml:"hostIPv4,omitempty" valid:"required,host"`
	Port     int    `yaml:"port,omitempty" valid:"required,port"`
	Tls      *Tls   `yaml:"tls,omitempty" valid:"optional"`
}

type Cgf struct {
	Enable                   bool   `yaml:"enable,omitempty" valid:"type(bool)"`
	HostIPv4                 string `yaml:"hostIPv4,omitempty" valid:"required,host"`
	Port                     int    `yaml:"port,omitempty" valid:"required,port"`
	ListenPort               int    `yaml:"listenPort,omitempty" valid:"required,port"`
	PassiveTransferPortRange struct {
		Start int `yaml:"start" valid:"optional,port"`
		End   int `yaml:"end" valid:"optional,port"`
	} `yaml:"passiveTransferPortRange,omitempty" valid:"optional"`
	Tls         *Tls   `yaml:"tls,omitempty" valid:"optional"`
	CdrFilePath string `yaml:"cdrFilePath,omitempty" valid:"optional"`
	// FtpUser and FtpPassword are the account the CGF logs in to the billing
	// server with, and the one its own FTP server accepts. Set both or neither.
	FtpUser     string `yaml:"ftpUser,omitempty" valid:"optional"`
	FtpPassword string `yaml:"ftpPassword,omitempty" valid:"optional"`
}

// validateFtpCredentials rejects a user without a password or the reverse: the
// missing one would fall back to the published default.
func (c *Cgf) validateFtpCredentials() error {
	if (c.FtpUser == "") != (c.FtpPassword == "") {
		return errors.New("cgf: set both ftpUser and ftpPassword, or neither")
	}
	return nil
}

// GetCgfFtpCredentials returns the CGF's FTP account, admin/free5gc unless
// configured.
func (c *Config) GetCgfFtpCredentials() (user, password string) {
	c.RLock()
	defer c.RUnlock()

	user, password = CgfDefaultFtpUser, CgfDefaultFtpPassword
	if c.Configuration == nil || c.Configuration.Cgf == nil {
		return user, password
	}
	if c.Configuration.Cgf.FtpUser != "" {
		user = c.Configuration.Cgf.FtpUser
	}
	if c.Configuration.Cgf.FtpPassword != "" {
		password = c.Configuration.Cgf.FtpPassword
	}
	return user, password
}

// GetNfHeartBeatTimer returns the fallback heartbeat interval in seconds.
func (c *Config) GetNfHeartBeatTimer() int32 {
	c.RLock()
	defer c.RUnlock()

	if c.Configuration != nil && c.Configuration.NfHeartBeatTimer > 0 {
		return c.Configuration.NfHeartBeatTimer
	}
	return nfheartbeat.DefaultTimer
}

func (c *Config) GetNfInstanceId() string {
	c.RLock()
	defer c.RUnlock()

	var nfInstanceId string

	logger.CfgLog.Debugf("Fetching nfInstanceId from env var \"%s\"", ChfDefaultNfInstanceIdEnvVar)

	if nfInstanceId = os.Getenv(ChfDefaultNfInstanceIdEnvVar); nfInstanceId == "" {
		logger.CfgLog.Debugf("No value found for \"%s\" env, fallback on config nfInstanceId : %s",
			ChfDefaultNfInstanceIdEnvVar, c.Configuration.NfInstanceId)
		return c.Configuration.NfInstanceId
	}

	if err := uuid.Validate(nfInstanceId); err != nil {
		logger.CfgLog.Errorf("Env var \"%s\" is not a valid uuid, "+
			"fallback on configuration nfInstanceId : %s", ChfDefaultNfInstanceIdEnvVar, c.Configuration.NfInstanceId)
		return c.Configuration.NfInstanceId
	}

	logger.CfgLog.Debugf("nfInstanceId from %s : %s", ChfDefaultNfInstanceIdEnvVar, nfInstanceId)

	return nfInstanceId
}

type Sbi struct {
	Scheme       string `yaml:"scheme" valid:"required,scheme"`
	RegisterIPv4 string `yaml:"registerIPv4,omitempty" valid:"required,host"` // IP that is registered at NRF.
	BindingIPv4  string `yaml:"bindingIPv4,omitempty" valid:"required,host"`  // IP used to run the server in the node.
	Port         int    `yaml:"port,omitempty" valid:"required,port"`
	Tls          *Tls   `yaml:"tls,omitempty" valid:"optional"`
}

func (s *Sbi) validate() (bool, error) {
	if tls := s.Tls; tls != nil {
		if result, err := tls.validate(); err != nil {
			return result, err
		}
	}

	result, err := govalidator.ValidateStruct(s)
	return result, appendInvalid(err)
}

type Tls struct {
	Verify bool   `yaml:"verify,omitempty" valid:"type(bool)"`
	Pem    string `yaml:"pem,omitempty" valid:"type(string),minstringlength(1),required"`
	Key    string `yaml:"key,omitempty" valid:"type(string),minstringlength(1),required"`
}

func (t *Tls) validate() (bool, error) {
	result, err := govalidator.ValidateStruct(t)
	return result, err
}

type Metrics struct {
	Enable      bool   `yaml:"enable" valid:"optional"`
	Scheme      string `yaml:"scheme" valid:"required,scheme"`
	BindingIPv4 string `yaml:"bindingIPv4,omitempty" valid:"required,host"` // IP used to run the server in the node.
	Port        int    `yaml:"port,omitempty" valid:"optional,port"`
	Tls         *Tls   `yaml:"tls,omitempty" valid:"optional"`
	Namespace   string `yaml:"namespace" valid:"optional"`
}

// This function is the mirror of the SBI one, I decided not to factor the code as it could in the future diverge.
// And it will reduce the cognitive overload when reading the function by not hiding the logic elsewhere.
func (m *Metrics) validate() (bool, error) {
	var errs govalidator.Errors

	if tls := m.Tls; tls != nil {
		if _, err := tls.validate(); err != nil {
			errs = append(errs, err)
		}
	}

	if _, err := govalidator.ValidateStruct(m); err != nil {
		errs = append(errs, err)
	}

	if len(errs) > 0 {
		return false, error(errs)
	}
	return true, nil
}

type Mongodb struct {
	Name string `yaml:"name" valid:"required, type(string)"`
	Url  string `yaml:"url" valid:"required"`
}

// Commenting the unused function
// func (m *Mongodb) validate() (bool, error) {
// 	pattern := `[-a-zA-Z0-9@:%._\+~#=]{1,256}\b([-a-zA-Z0-9()@:%_\+.~#?&//=]*)`
// 	if result := govalidator.StringMatches(m.Url, pattern); !result {
// 		err := fmt.Errorf("Invalid Url: %s", m.Url)
// 		return result, err
// 	}
// 	result, err := govalidator.ValidateStruct(m)
// 	return result, err
// }

func appendInvalid(err error) error {
	var errs govalidator.Errors

	if err == nil {
		return nil
	}

	es := err.(govalidator.Errors).Errors()
	for _, e := range es {
		errs = append(errs, fmt.Errorf("invalid %w", e))
	}

	return error(errs)
}

func (c *Config) GetVersion() string {
	c.RLock()
	defer c.RUnlock()

	if c.Info.Version != "" {
		return c.Info.Version
	}
	return ""
}

func (c *Config) SetLogEnable(enable bool) {
	c.Lock()
	defer c.Unlock()

	if c.Logger == nil {
		logger.CfgLog.Warnf("Logger should not be nil")
		c.Logger = &Logger{
			Enable: enable,
			Level:  "info",
		}
	} else {
		c.Logger.Enable = enable
	}
}

func (c *Config) SetLogLevel(level string) {
	c.Lock()
	defer c.Unlock()

	if c.Logger == nil {
		logger.CfgLog.Warnf("Logger should not be nil")
		c.Logger = &Logger{
			Level: level,
		}
	} else {
		c.Logger.Level = level
	}
}

func (c *Config) SetLogReportCaller(reportCaller bool) {
	c.Lock()
	defer c.Unlock()

	if c.Logger == nil {
		logger.CfgLog.Warnf("Logger should not be nil")
		c.Logger = &Logger{
			Level:        "info",
			ReportCaller: reportCaller,
		}
	} else {
		c.Logger.ReportCaller = reportCaller
	}
}

func (c *Config) GetLogEnable() bool {
	c.RLock()
	defer c.RUnlock()
	if c.Logger == nil {
		logger.CfgLog.Warnf("Logger should not be nil")
		return false
	}
	return c.Logger.Enable
}

func (c *Config) GetLogLevel() string {
	c.RLock()
	defer c.RUnlock()
	if c.Logger == nil {
		logger.CfgLog.Warnf("Logger should not be nil")
		return "info"
	}
	return c.Logger.Level
}

func (c *Config) GetLogReportCaller() bool {
	c.RLock()
	defer c.RUnlock()
	if c.Logger == nil {
		logger.CfgLog.Warnf("Logger should not be nil")
		return false
	}
	return c.Logger.ReportCaller
}

func (c *Config) GetSbiBindingAddr() string {
	c.RLock()
	defer c.RUnlock()
	return c.GetSbiBindingIP() + ":" + strconv.Itoa(c.GetSbiPort())
}

func (c *Config) GetSbiBindingIP() string {
	c.RLock()
	defer c.RUnlock()
	bindIP := "0.0.0.0"
	if c.Configuration == nil || c.Configuration.Sbi == nil {
		return bindIP
	}
	if c.Configuration.Sbi.BindingIPv4 != "" {
		if bindIP = os.Getenv(c.Configuration.Sbi.BindingIPv4); bindIP != "" {
			logger.CfgLog.Infof("Parsing ServerIPv4 [%s] from ENV Variable", bindIP)
		} else {
			bindIP = c.Configuration.Sbi.BindingIPv4
		}
	}
	return bindIP
}

func (c *Config) GetSbiPort() int {
	c.RLock()
	defer c.RUnlock()
	if c.Configuration != nil && c.Configuration.Sbi != nil && c.Configuration.Sbi.Port != 0 {
		return c.Configuration.Sbi.Port
	}
	return ChfSbiDefaultPort
}

func (c *Config) GetSbiScheme() string {
	c.RLock()
	defer c.RUnlock()
	if c.Configuration != nil && c.Configuration.Sbi != nil && c.Configuration.Sbi.Scheme != "" {
		return c.Configuration.Sbi.Scheme
	}
	return ChfSbiDefaultScheme
}

func (c *Config) GetCertPemPath() string {
	c.RLock()
	defer c.RUnlock()
	return c.Configuration.Sbi.Tls.Pem
}

func (c *Config) GetCertKeyPath() string {
	c.RLock()
	defer c.RUnlock()
	return c.Configuration.Sbi.Tls.Key
}

func (c *Config) AreMetricsEnabled() bool {
	c.RLock()
	defer c.RUnlock()
	if c.Configuration != nil && c.Configuration.Metrics != nil {
		return c.Configuration.Metrics.Enable
	}
	return ChfMetricsDefaultEnabled
}

func (c *Config) GetMetricsScheme() string {
	c.RLock()
	defer c.RUnlock()
	if c.Configuration != nil && c.Configuration.Metrics != nil && c.Configuration.Metrics.Scheme != "" {
		return c.Configuration.Metrics.Scheme
	}
	return ChfMetricsDefaultScheme
}

func (c *Config) GetMetricsPort() int {
	c.RLock()
	defer c.RUnlock()
	if c.Configuration != nil && c.Configuration.Metrics != nil && c.Configuration.Metrics.Port != 0 {
		return c.Configuration.Metrics.Port
	}
	return ChfMetricsDefaultPort
}

func (c *Config) GetMetricsBindingIP() string {
	c.RLock()
	defer c.RUnlock()
	bindIP := "0.0.0.0"

	if c.Configuration == nil || c.Configuration.Metrics == nil {
		return bindIP
	}

	if c.Configuration.Metrics.BindingIPv4 != "" {
		if bindIP = os.Getenv(c.Configuration.Metrics.BindingIPv4); bindIP != "" {
			logger.CfgLog.Infof("Parsing ServerIPv4 [%s] from ENV Variable", bindIP)
		} else {
			bindIP = c.Configuration.Metrics.BindingIPv4
		}
	}
	return bindIP
}

func (c *Config) GetMetricsBindingAddr() string {
	c.RLock()
	defer c.RUnlock()
	return c.GetMetricsBindingIP() + ":" + strconv.Itoa(c.GetMetricsPort())
}

func (c *Config) GetMetricsCertPemPath() string {
	// We can see if there is a benefit to factor this tls key/pem with the sbi ones
	c.RLock()
	defer c.RUnlock()

	if c.Configuration.Metrics != nil && c.Configuration.Metrics.Tls != nil {
		return c.Configuration.Metrics.Tls.Pem
	}
	return ""
}

func (c *Config) GetMetricsCertKeyPath() string {
	c.RLock()
	defer c.RUnlock()

	if c.Configuration.Metrics != nil && c.Configuration.Metrics.Tls != nil {
		return c.Configuration.Metrics.Tls.Key
	}
	return ""
}

func (c *Config) GetMetricsNamespace() string {
	c.RLock()
	defer c.RUnlock()
	if c.Configuration.Metrics != nil && c.Configuration.Metrics.Namespace != "" {
		return c.Configuration.Metrics.Namespace
	}
	return ChfMetricsDefaultNamespace
}

// GetIdleTimeout returns the HTTP server idle timeout. Omitted values preserve
// the previous 1ms timeout; an explicit zero disables the timeout.
func (c *Config) GetIdleTimeout() time.Duration {
	c.RLock()
	defer c.RUnlock()
	if c.Configuration == nil || c.Configuration.IdleTimeout == nil {
		return time.Millisecond
	}
	return *c.Configuration.IdleTimeout
}

// GetReadIdleTimeout returns the HTTP/2 client health-check timeout.
func (c *Config) GetReadIdleTimeout() time.Duration {
	c.RLock()
	defer c.RUnlock()
	if c.Configuration == nil || c.Configuration.ReadIdleTimeout == nil {
		return time.Second
	}
	return *c.Configuration.ReadIdleTimeout
}

// GetPingTimeout returns the HTTP/2 client health-check timeout.
func (c *Config) GetPingTimeout() time.Duration {
	c.RLock()
	defer c.RUnlock()
	if c.Configuration == nil || c.Configuration.PingTimeout == nil {
		return 2 * time.Second
	}
	return *c.Configuration.PingTimeout
}

// GetTLSVerify controls outgoing SBI server certificate verification.
// Configuration is read before traffic starts; omitted verify retains false.
func (c *Config) GetTLSVerify() bool {
	if c == nil {
		return false
	}
	c.RLock()
	defer c.RUnlock()
	return c.Configuration != nil && c.Configuration.Sbi != nil &&
		c.Configuration.Sbi.Tls != nil && c.Configuration.Sbi.Tls.Verify
}
