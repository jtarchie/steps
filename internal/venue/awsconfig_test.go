package venue

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
)

// countAWSLoads swaps the process's loader and cache for one that counts loads per region, failing the first `fail` loads of each. Its callers are serial for that reason.
func countAWSLoads(t *testing.T, fail int) map[string]int {
	t.Helper()

	savedLoad, savedConfigs := loadAWSConfig, awsConfigs

	t.Cleanup(func() { loadAWSConfig, awsConfigs = savedLoad, savedConfigs })

	awsConfigs = map[string]aws.Config{}
	loads := map[string]int{}

	loadAWSConfig = func(_ context.Context, region string) (aws.Config, error) {
		loads[region]++

		if loads[region] <= fail {
			return aws.Config{}, errors.New("credentials unreachable")
		}

		return aws.Config{Region: region}, nil
	}

	return loads
}

func TestAWSConfigLoadsOncePerRegionAndOnlyCachesSuccess(t *testing.T) {
	loads := countAWSLoads(t, 1)
	worker := Worker{URL: "aws://i-0abc123def456789?region=us-test-1", Region: "us-test-1"}

	_, err := ec2For(t.Context(), worker)
	if !errors.Is(err, ErrWorker) {
		t.Fatalf("first ec2For = %v, want the failed load as an ErrWorker", err)
	}

	for range 2 {
		_, err = ec2For(t.Context(), worker)
		if err != nil {
			t.Fatalf("ec2For: %v", err)
		}

		_, err = ssmAPIFor(t.Context(), worker)
		if err != nil {
			t.Fatalf("ssmAPIFor: %v", err)
		}
	}

	if loads["us-test-1"] != 2 {
		t.Fatalf("loaded us-test-1 %d times, want 2: the failed load retried once, then one load served every client", loads["us-test-1"])
	}
}

func TestAWSConfigWithNoRegionFailsEC2ClearlyAndIsNotCached(t *testing.T) {
	loads := countAWSLoads(t, 0)
	worker := Worker{URL: "aws://i-0abc123def456789"}

	for range 2 {
		_, err := ec2For(t.Context(), worker)
		if err == nil || !strings.Contains(err.Error(), "no AWS region") {
			t.Fatalf("ec2For with no region = %v, want the no-region error", err)
		}
	}

	if loads[""] != 2 {
		t.Fatalf("loaded the regionless config %d times, want 2: a config with no region is a failure and is not cached", loads[""])
	}
}
