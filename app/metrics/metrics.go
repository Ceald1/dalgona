package metrics

import (
	"context"
	"fmt"
	"os"

	"charm.land/log/v2"
	"github.com/Ceald1/dalgona/app/bpf/network"
	"github.com/Ceald1/dalgona/app/k8s_d"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	v1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"
)

func strKey(s string) network.NetworkStrKey {
	var k network.NetworkStrKey
	for i := 0; i < len(s) && i < len(k.Name)-1; i++ {
		k.Name[i] = int8(s[i])
	}
	return k
}

func UpdateMetricsSecret(client *kubernetes.Clientset, bpfObjs *network.NetworkObjects) {
	metrics := bpfObjs.MetricsPacketsPerSecond
	if metrics == nil {
		log.Warn("nil map")
	}
	secretName := fmt.Sprintf("%s-metrics", os.Getenv("NODE_NAME"))
	var key network.NetworkStrKey
	if err := bpfObjs.NUM_PACKETS_KEY.Get(&key); err != nil {
		log.Warn(err.Error())
	}

	var number_of_packets uint64
	if err := metrics.Lookup(key, &number_of_packets); err != nil {
		log.Warn(err.Error())
	}
	secret, err := client.CoreV1().Secrets(k8s_d.NS).Get(context.Background(), secretName, v1.GetOptions{})
	if err != nil {
		secret = &corev1.Secret{Data: map[string][]byte{
			"number_of_packets_second": []byte(fmt.Sprintf("%d", number_of_packets)),
		},
			ObjectMeta: metav1.ObjectMeta{
				Name:      secretName,
				Namespace: k8s_d.NS,
				Labels:    map[string]string{"dalgona/type": "metrics"},
			}}
		_, err = client.CoreV1().Secrets(k8s_d.NS).Create(context.Background(), secret, v1.CreateOptions{})
		if err != nil {
			log.Warn(err.Error())
		}
	}
	secret.Data = make(map[string][]byte)
	secret.Data["number_of_packets_second"] = []byte(fmt.Sprintf("%d", number_of_packets))
	_, err = client.CoreV1().Secrets(k8s_d.NS).Update(context.Background(), secret, v1.UpdateOptions{})
	if err != nil {
		log.Warn(err.Error())
	}
	log.Info(fmt.Sprintf("currently at %d packets being sent", number_of_packets))
}
