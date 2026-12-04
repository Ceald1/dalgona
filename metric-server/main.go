package main

import (
	"net/http"
	"strings"

	"context"
	"fmt"

	"charm.land/log/v2"
	LOG "charm.land/log/v2"
	"github.com/Ceald1/dalgona/app/k8s_d"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promauto"
	"github.com/prometheus/client_golang/prometheus/promhttp"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"

	"strconv"
)

var (
	ctx = context.Background()
)

// get the number of packets processed per second from secret and return as a string map of floats
func FetchMetrics(client *kubernetes.Clientset) (result map[string]float64, err error) {
	secrets, err := client.CoreV1().Secrets("dalgona-secrets").List(ctx, metav1.ListOptions{LabelSelector: "dalgona/type=metrics"})
	if err != nil {
		return nil, err
	}
	result = make(map[string]float64)
	for _, secret := range secrets.Items {
		value := secret.Data["number_of_packets_second"]
		converted, err := strconv.Atoi(string(value))

		if err != nil {
			LOG.Warn(err.Error())
			result[secret.Name] = 0
			continue
		}
		result[secret.Name] = float64(converted)
	}
	return result, nil
}

func FetchSecretNames(client *kubernetes.Clientset) (result []string, err error) {
	secrets, err := client.CoreV1().Secrets("dalgona-secrets").List(ctx, metav1.ListOptions{LabelSelector: "dalgona/type=metrics"})
	if err != nil {
		return nil, err
	}
	for _, secret := range secrets.Items {
		result = append(result, secret.Name)
	}

	return result, nil
}

func FetchSecret(client *kubernetes.Clientset, secretName string) (result float64, err error) {
	secret, err := client.CoreV1().Secrets("dalgona-secrets").Get(ctx, secretName, metav1.GetOptions{})
	if err != nil {
		return 0, err
	}
	converted, err := strconv.Atoi(string(secret.Data["number_of_packets_second"]))
	if err != nil {
		return 0, err
	}
	result = float64(converted)
	return
}

type Metrics struct {
	NumberOfPackets prometheus.Counter
}

// register metrics
func register(reg prometheus.Registerer, m *Metrics, client *kubernetes.Clientset) {
	LOG.Info("registering...")
	secretNames, err := FetchSecretNames(client)
	if err != nil {
		log.Fatal(err.Error())
	}
	for _, secret := range secretNames {
		promauto.With(reg).NewCounterFunc(prometheus.CounterOpts{
			Name: fmt.Sprintf("number_of_packets_second_%s", strings.TrimSuffix(strings.ReplaceAll(secret, "-", "_"), "_metrics")),
			Help: "number of packets per second being processed/routed",
		}, func() float64 {
			result, err := FetchSecret(client, secret)
			if err != nil {
				log.Warn(err.Error())
			}
			return result
		})
	}
}

func main() {
	client, err := k8s_d.NewClient()
	if err != nil {
		log.Fatal(err.Error())
	}
	m := &Metrics{}
	reg := prometheus.NewRegistry()
	register(reg, m, client)
	http.Handle("/metrics", promhttp.HandlerFor(reg, promhttp.HandlerOpts{}))
	http.ListenAndServe(":2112", nil)
}
