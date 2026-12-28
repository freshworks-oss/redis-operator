package k8s

import (
	"fmt"

	redisfailoverv1 "github.com/freshworks/redis-operator/api/redisfailover/v1"
	"github.com/freshworks/redis-operator/metrics"
	"k8s.io/apimachinery/pkg/api/errors"
)

// GetRedisPassword retreives password from kubernetes secret or, if
// unspecified, returns a blank string
func GetRedisPassword(s Services, rf *redisfailoverv1.RedisFailover) (string, error) {
	return getPassword(s, rf, rf.Spec.Auth.SecretPath)
}

// GetSentinelPassword retrieves the password protecting the Sentinels' port, or a blank
// string when auth.sentinelSecretPath is unset (Sentinels then accept unauthenticated clients).
func GetSentinelPassword(s Services, rf *redisfailoverv1.RedisFailover) (string, error) {
	return getPassword(s, rf, rf.Spec.Auth.SentinelSecretPath)
}

func getPassword(s Services, rf *redisfailoverv1.RedisFailover, secretPath string) (string, error) {
	if secretPath == "" {
		// no auth settings specified, return blank password
		return "", nil
	}

	secret, err := s.GetSecret(rf.ObjectMeta.Namespace, secretPath)
	if err != nil {
		return "", err
	}

	if password, ok := secret.Data["password"]; ok {
		return string(password), nil
	}

	return "", fmt.Errorf("secret \"%s\" does not have a password field", secretPath)
}

func recordMetrics(namespace string, kind string, object string, operation string, err error, metricsRecorder metrics.Recorder) {
	if nil == err {
		metricsRecorder.RecordK8sOperation(namespace, kind, object, operation, metrics.SUCCESS, metrics.NOT_APPLICABLE)
	} else if errors.IsForbidden(err) {
		metricsRecorder.RecordK8sOperation(namespace, kind, object, operation, metrics.FAIL, metrics.K8S_FORBIDDEN_ERR)
	} else if errors.IsUnauthorized(err) {
		metricsRecorder.RecordK8sOperation(namespace, kind, object, operation, metrics.FAIL, metrics.K8S_UNAUTH)
	} else if errors.IsNotFound(err) {
		metricsRecorder.RecordK8sOperation(namespace, kind, object, operation, metrics.FAIL, metrics.K8S_NOT_FOUND)
	} else {
		metricsRecorder.RecordK8sOperation(namespace, kind, object, operation, metrics.FAIL, metrics.K8S_MISC)
	}
}
