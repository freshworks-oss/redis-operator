package service_test

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"

	redisfailoverv1 "github.com/freshworks/redis-operator/api/redisfailover/v1"
	"github.com/freshworks/redis-operator/log"
	"github.com/freshworks/redis-operator/metrics"
	mK8SService "github.com/freshworks/redis-operator/mocks/service/k8s"
	mRedisService "github.com/freshworks/redis-operator/mocks/service/redis"
	rfservice "github.com/freshworks/redis-operator/operator/redisfailover/service"
)

const sentinelSecret = "dbaas-redis--p--s--sentinel"

func secretWithPassword(pw string) *corev1.Secret {
	return &corev1.Secret{Data: map[string][]byte{"password": []byte(pw)}}
}

func envByName(env []corev1.EnvVar, name string) *corev1.EnvVar {
	for i := range env {
		if env[i].Name == name {
			return &env[i]
		}
	}
	return nil
}

func ensureSentinelDeployment(t *testing.T, rf *redisfailoverv1.RedisFailover) *appsv1.Deployment {
	var got *appsv1.Deployment
	ms := &mK8SService.Services{}
	ms.On("GetStatefulSet", namespace, mock.Anything).Once().Return(nil, errors.NewNotFound(schema.GroupResource{}, ""))
	ms.On("CreateOrUpdatePodDisruptionBudget", namespace, mock.Anything).Once().Return(nil, nil)
	ms.On("CreateOrUpdateDeployment", namespace, mock.Anything).Once().Run(func(args mock.Arguments) {
		got = args.Get(1).(*appsv1.Deployment)
	}).Return(nil)
	client := rfservice.NewRedisFailoverKubeClient(ms, log.Dummy, metrics.Dummy)
	assert.NoError(t, client.EnsureSentinelDeployment(rf, nil, []metav1.OwnerReference{}))
	return got
}

func TestSentinelDeploymentWithoutSentinelAuthIsUnchanged(t *testing.T) {
	rf := generateRF()
	rf.Spec.Sentinel.Exporter.Enabled = true
	d := ensureSentinelDeployment(t, rf)

	assert.Equal(t, []string{"cp", "/redis/sentinel.conf", "/redis-writable/sentinel.conf"}, d.Spec.Template.Spec.InitContainers[0].Command)
	assert.Empty(t, d.Spec.Template.Spec.InitContainers[0].Env)
	for _, c := range d.Spec.Template.Spec.Containers {
		assert.Nil(t, envByName(c.Env, "REDISCLI_AUTH"), c.Name)
		assert.Nil(t, envByName(c.Env, "REDIS_PASSWORD"), c.Name)
	}
}

func TestSentinelDeploymentWithSentinelAuth(t *testing.T) {
	rf := generateRF()
	rf.Spec.Sentinel.Exporter.Enabled = true
	rf.Spec.Auth.SentinelSecretPath = sentinelSecret
	d := ensureSentinelDeployment(t, rf)
	spec := d.Spec.Template.Spec

	fromSecret := func(e *corev1.EnvVar) {
		if assert.NotNil(t, e) {
			assert.Equal(t, sentinelSecret, e.ValueFrom.SecretKeyRef.Name)
			assert.Equal(t, "password", e.ValueFrom.SecretKeyRef.Key)
			assert.Empty(t, e.Value, "the password must come from the secret, not a literal")
		}
	}

	// sentinel.conf gets the password from the env in the init container, not from the ConfigMap.
	initC := spec.InitContainers[0]
	fromSecret(envByName(initC.Env, "SENTINEL_PASSWORD"))
	script := strings.Join(initC.Command, " ")
	assert.Contains(t, script, "requirepass")
	assert.Contains(t, script, `printf '\nrequirepass`, "source conf may lack a trailing newline")
	assert.Contains(t, script, "sentinel sentinel-pass")
	assert.Contains(t, script, `"$SENTINEL_PASSWORD"`)

	// probes, kubectl-exec'd redis-cli and the exporter log in with it.
	var sentinel, exporter *corev1.Container
	for i := range spec.Containers {
		switch spec.Containers[i].Name {
		case "sentinel":
			sentinel = &spec.Containers[i]
		case "sentinel-exporter":
			exporter = &spec.Containers[i]
		}
	}
	if assert.NotNil(t, sentinel) && assert.NotNil(t, exporter) {
		fromSecret(envByName(sentinel.Env, "REDISCLI_AUTH"))
		fromSecret(envByName(exporter.Env, "REDIS_PASSWORD"))
		assert.Nil(t, envByName(sentinel.Env, "SENTINEL_REDIS_USER"))
	}

	// ...and never lands in the ConfigMap.
	var cm *corev1.ConfigMap
	ms := &mK8SService.Services{}
	ms.On("CreateOrUpdateConfigMap", namespace, mock.Anything).Once().Run(func(args mock.Arguments) {
		cm = args.Get(1).(*corev1.ConfigMap)
	}).Return(nil)
	client := rfservice.NewRedisFailoverKubeClient(ms, log.Dummy, metrics.Dummy)
	assert.NoError(t, client.EnsureSentinelConfigMap(rf, nil, []metav1.OwnerReference{}))
	assert.NotContains(t, cm.Data["sentinel.conf"], "requirepass")
	assert.NotContains(t, cm.Data["sentinel.conf"], "sentinel-pass")
}

func TestSentinelDeploymentWithSentinelRedisUserRestartsSentinels(t *testing.T) {
	rf := generateRF()
	rf.Spec.Auth.SentinelSecretPath = sentinelSecret
	before := ensureSentinelDeployment(t, rf)

	rf = generateRF()
	rf.Spec.Auth.SentinelSecretPath = sentinelSecret
	rf.Spec.Auth.SentinelRedisUser = true
	after := ensureSentinelDeployment(t, rf)

	e := envByName(after.Spec.Template.Spec.Containers[0].Env, "SENTINEL_REDIS_USER")
	if assert.NotNil(t, e) {
		assert.Equal(t, "sentinel", e.Value)
	}
	assert.NotEqual(t, before.Spec.Template.Spec.Containers[0].Env, after.Spec.Template.Spec.Containers[0].Env)
}

func TestRedisShutdownScriptAuthenticatesItsSentinelCalls(t *testing.T) {
	gen := func(rf *redisfailoverv1.RedisFailover) (cm *corev1.ConfigMap) {
		ms := &mK8SService.Services{}
		ms.On("CreateOrUpdateConfigMap", namespace, mock.Anything).Once().Run(func(args mock.Arguments) {
			cm = args.Get(1).(*corev1.ConfigMap)
		}).Return(nil)
		client := rfservice.NewRedisFailoverKubeClient(ms, log.Dummy, metrics.Dummy)
		assert.NoError(t, client.EnsureRedisShutdownConfigMap(rf, nil, []metav1.OwnerReference{}))
		return cm
	}

	plain := gen(generateRF())
	assert.NotContains(t, plain.Data["shutdown.sh"], "SENTINEL_PASSWORD")

	rf := generateRF()
	rf.Spec.Auth.SentinelSecretPath = sentinelSecret
	authed := gen(rf)
	script := authed.Data["shutdown.sh"]
	assert.Contains(t, script, `REDISCLI_AUTH="${SENTINEL_PASSWORD}" redis-cli -h ${RFS_TEST_SERVICE_HOST} -p ${RFS_TEST_SERVICE_PORT_SENTINEL} --csv SENTINEL get-master-addr-by-name`)
	assert.Contains(t, script, `REDISCLI_AUTH="${SENTINEL_PASSWORD}" redis-cli -h ${RFS_TEST_SERVICE_HOST} -p ${RFS_TEST_SERVICE_PORT_SENTINEL} SENTINEL failover`)
	// the redis save at the end still uses the redis password
	assert.Contains(t, script, "export REDISCLI_AUTH=${REDIS_PASSWORD}")
}

func TestSentinelCredentialIsUsedForEverySentinelCall(t *testing.T) {
	rf := generateRF()
	rf.Spec.Auth.SentinelSecretPath = sentinelSecret
	rf.Spec.Auth.SecretPath = "redis-secret"

	ms := &mK8SService.Services{}
	ms.On("GetSecret", namespace, sentinelSecret).Return(secretWithPassword("sentinelpw"), nil)
	ms.On("GetSecret", namespace, "redis-secret").Return(secretWithPassword("redispw"), nil)
	mr := &mRedisService.Client{}

	checker := rfservice.NewRedisFailoverChecker(ms, mr, log.DummyLogger{}, metrics.Dummy)
	mr.On("GetNumberSentinelsInMemory", "1.1.1.1", "sentinelpw").Return(rf.Spec.Sentinel.Replicas, nil)
	mr.On("GetNumberSentinelSlavesInMemory", "1.1.1.1", "sentinelpw").Return(rf.Spec.Redis.Replicas-1, nil)
	mr.On("GetSentinelMonitor", "1.1.1.1", "mymaster", "sentinelpw").Return("2.2.2.2", "6379", nil)
	assert.NoError(t, checker.CheckSentinelNumberInMemory("1.1.1.1", rf))
	assert.NoError(t, checker.CheckSentinelSlavesNumberInMemory("1.1.1.1", rf))
	assert.NoError(t, checker.CheckSentinelMonitor(rf, "1.1.1.1", "mymaster", "2.2.2.2", "6379"))

	healer := rfservice.NewRedisFailoverHealer(ms, mr, log.DummyLogger{})
	mr.On("ResetSentinel", "1.1.1.1", "sentinelpw").Return(nil)
	mr.On("SetCustomSentinelConfig", "1.1.1.1", "mymaster", "sentinelpw", rf.Spec.Sentinel.CustomConfig).Return(nil)
	assert.NoError(t, healer.RestoreSentinel("1.1.1.1", rf))
	assert.NoError(t, healer.SetSentinelCustomConfig("1.1.1.1", rf))

	// Sentinels keep logging in to redis with the redis default password...
	mr.On("MonitorRedisWithPort", "1.1.1.1", "2.2.2.2", "0", "2", "redispw", "mymaster", "sentinelpw", "").Once().Return(nil)
	assert.NoError(t, healer.NewSentinelMonitor("1.1.1.1", "2.2.2.2", rf))

	// ...until sentinelRedisUser is set: then the limited user and the sentinel password.
	rf.Spec.Auth.SentinelRedisUser = true
	mr.On("MonitorRedisWithPort", "1.1.1.1", "2.2.2.2", "6379", "2", "sentinelpw", "mymaster", "sentinelpw", "sentinel").Once().Return(nil)
	assert.NoError(t, healer.NewSentinelMonitorWithPort("1.1.1.1", "2.2.2.2", "6379", rf))

	mr.AssertExpectations(t)
}

func TestSentinelSecretWithoutPasswordIsAnError(t *testing.T) {
	rf := generateRF()
	rf.Spec.Auth.SentinelSecretPath = sentinelSecret
	ms := &mK8SService.Services{}
	ms.On("GetSecret", namespace, sentinelSecret).Return(&corev1.Secret{}, nil)
	checker := rfservice.NewRedisFailoverChecker(ms, &mRedisService.Client{}, log.DummyLogger{}, metrics.Dummy)

	// no connection is attempted without a credential: the Sentinel would just answer NOAUTH
	assert.Error(t, checker.CheckSentinelNumberInMemory("1.1.1.1", rf))
}
