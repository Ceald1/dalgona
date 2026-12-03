package k8s_d

import (
	"context"
	"fmt"
	"net"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"

	"errors"

	"charm.land/log/v2"
	wg "github.com/Ceald1/dalgona/app/wireguard"
	"golang.zx2c4.com/wireguard/wgctrl/wgtypes"
	corev1 "k8s.io/api/core/v1"
	discoveryv1 "k8s.io/api/discovery/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/fields"
	"k8s.io/client-go/informers"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/cache"
	"k8s.io/client-go/tools/clientcmd"
)

var NS = "dalgona-secrets"
var SecretNameBase = "pub-key"

func NewClient() (client *kubernetes.Clientset, err error) {
	config, err := rest.InClusterConfig()
	if err != nil {
		kubeconfig := os.Getenv("KUBECONFIG")
		config, err = clientcmd.BuildConfigFromFlags("", kubeconfig)
		if err != nil {
			return
		}
	}
	client, err = kubernetes.NewForConfig(config)
	return
}

func NewServiceInformer(client *kubernetes.Clientset, period time.Duration) cache.SharedIndexInformer {
	filter := fields.OneTermEqualSelector("spec.nodeName", os.Getenv("NODE_NAME")).String()

	factory := informers.NewSharedInformerFactoryWithOptions(client, period, informers.WithTweakListOptions(
		func(lo *metav1.ListOptions) {
			lo.FieldSelector = filter
		},
	))

	informer := factory.Core().V1().Services().Informer()
	return informer // just care about services
}

func NewPodInformer(client *kubernetes.Clientset, period time.Duration) cache.SharedIndexInformer {
	filter := fields.OneTermEqualSelector("spec.nodeName", os.Getenv("NODE_NAME")).String()

	factory := informers.NewSharedInformerFactoryWithOptions(client, period, informers.WithTweakListOptions(
		func(lo *metav1.ListOptions) {
			lo.FieldSelector = filter
		},
	))

	informer := factory.Core().V1().Pods().Informer()
	return informer // just care about pods
}

type IPsAndServices map[string]string

// per node function, spits out IPsAndServices type (string map of strings)

func GetIPs(client *kubernetes.Clientset) (results IPsAndServices, err error) {
	ctx := context.Background()
	nodeName := os.Getenv("NODE_NAME")
	if nodeName == "" {
		return nil, errors.New("NODE_NAME is not set")
	}

	// Pods: spec.nodeName is a valid field selector here
	pods, err := client.CoreV1().Pods("").List(ctx, metav1.ListOptions{
		FieldSelector: fields.OneTermEqualSelector("spec.nodeName", nodeName).String(),
	})
	if err != nil {
		return nil, err
	}
	results = make(IPsAndServices)
	for _, pod := range pods.Items {
		ip := pod.Status.PodIP
		if ip == "" || pod.Spec.HostNetwork {
			continue
		}
		//log.Info(fmt.Sprintf("discovered pod %s in namespace %s", pod.Name, pod.Namespace))
		results[fmt.Sprintf("%s.%s.cluster.local", strings.ReplaceAll(ip, ".", "-"), pod.Namespace)] = ip
	}

	// Services: no field selector (Services don't have spec.nodeName)
	services, err := client.CoreV1().Services("").List(ctx, metav1.ListOptions{LabelSelector: "dalgona/type!=metrics"})
	if err != nil {
		return nil, err
	}
	headless := make(map[string]bool) // key: "<name>.<namespace>"
	for _, service := range services.Items {
		name := strings.ReplaceAll(service.Name, "_", "-")
		//log.Info(fmt.Sprintf("discovered service %s in namespace %s", name, service.Namespace))
		switch service.Spec.ClusterIP {
		case "":
			continue
		case corev1.ClusterIPNone:
			headless[service.Namespace+"/"+service.Name] = true
		default:
			results[fmt.Sprintf("%s.%s.cluster.local", name, service.Namespace)] = service.Spec.ClusterIP
		}
	}

	// Endpoints: headless services have no ClusterIP, so use a ready endpoint address
	slices, err := client.DiscoveryV1().EndpointSlices("").List(ctx, metav1.ListOptions{})
	if err != nil {
		return nil, err
	}
	for _, slice := range slices.Items {
		svcName := slice.Labels[discoveryv1.LabelServiceName]
		if svcName == "" || !headless[slice.Namespace+"/"+svcName] {
			continue
		}
		key := fmt.Sprintf("%s.%s.cluster.local", strings.ReplaceAll(svcName, "_", "-"), slice.Namespace)
		for _, ep := range slice.Endpoints {
			if ep.Conditions.Ready != nil && !*ep.Conditions.Ready {
				continue
			}
			//log.Info(fmt.Sprintf("discovered endpoint %s", ep.Addresses))
			if len(ep.Addresses) > 0 {
				results[key] = ep.Addresses[0]
				break
			}
		}
	}

	return results, nil
}

func ipv4Addrs(ep discoveryv1.Endpoint) []string {
	var out []string
	for _, addr := range ep.Addresses {
		if ip := net.ParseIP(addr); ip != nil && ip.To4() != nil {
			out = append(out, addr)
		}
	}
	return out
}

func WatchIPs(client *kubernetes.Clientset, ips *IPsAndServices, mu *sync.RWMutex) (err error) {
	targetNode := os.Getenv("NODE_NAME")
	factory := informers.NewSharedInformerFactory(client, 1*time.Second)

	podInformer := factory.Core().V1().Pods().Informer()
	svcInformer := factory.Core().V1().Services().Informer()
	endpointInformer := factory.Discovery().V1().EndpointSlices().Informer()
	_, err = podInformer.AddEventHandler(cache.ResourceEventHandlerFuncs{
		AddFunc: func(obj interface{}) {
			pod, ok := obj.(*corev1.Pod)
			if !ok || pod.Status.PodIP == "" || pod.Spec.NodeName != targetNode {
				return
			}
			mu.Lock()
			(*ips)[pod.Name] = pod.Status.PodIP
			//log.Info(fmt.Sprintf("added pod %s", pod.Name))
			mu.Unlock()
		},
		UpdateFunc: func(oldObj, newObj interface{}) {
			pod, ok := newObj.(*corev1.Pod)
			if !ok || pod.Status.PodIP == "" {
				return
			}
			oldPod, ok := newObj.(*corev1.Pod)
			if !ok || oldPod.Status.PodIP == "" {
				return
			}
			mu.Lock()
			delete((*ips), oldPod.Name)
			(*ips)[pod.Name] = pod.Status.PodIP
			//log.Info(fmt.Sprintf("updated pod %s", pod.Name))
			mu.Unlock()

		},
		DeleteFunc: func(obj interface{}) {
			pod, ok := obj.(*corev1.Pod)
			if !ok || pod.Status.PodIP == "" || pod.Spec.NodeName != targetNode {
				return
			}
			mu.Lock()
			delete((*ips), pod.Name)
			//log.Info(fmt.Sprintf("removed pod %s", pod.Name))
			mu.Unlock()
		},
	})
	if err != nil {
		return err
	}
	_, err = svcInformer.AddEventHandler(cache.ResourceEventHandlerFuncs{
		AddFunc: func(obj interface{}) {
			svc, ok := obj.(*corev1.Service)
			if !ok || svc.Spec.ClusterIP == "" {
				return
			}
			mu.Lock()
			(*ips)[svc.Name] = svc.Spec.ClusterIP
			//log.Info(fmt.Sprintf("added service: %s", svc.Name))
			mu.Unlock()
		},
		UpdateFunc: func(oldObj, newObj interface{}) {
			svc, ok := newObj.(*corev1.Service)
			if !ok || svc.Spec.ClusterIP == "" {
				return
			}
			oldsvc, ok := newObj.(*corev1.Service)
			if !ok || oldsvc.Spec.ClusterIP == "" {
				return
			}
			mu.Lock()
			delete((*ips), oldsvc.Name)
			(*ips)[svc.Name] = svc.Spec.ClusterIP
			//log.Info(fmt.Sprintf("updated service %s", svc.Name))
			mu.Unlock()

		},
		DeleteFunc: func(obj interface{}) {
			svc, ok := obj.(*corev1.Service)
			if !ok || svc.Spec.ClusterIP == "" {
				return
			}
			mu.Lock()
			delete((*ips), svc.Name)
			//log.Info(fmt.Sprintf("removed service %s", svc.Name))
			mu.Unlock()
		},
	})
	if err != nil {
		return err
	}

	setEndpoint := func(obj interface{}) {
		slice, ok := obj.(*discoveryv1.EndpointSlice)
		if !ok {
			return
		}
		key := slice.Labels[discoveryv1.LabelServiceName] + ".endpoints"
		addr := ""
		for _, ep := range slice.Endpoints {
			if ep.NodeName == nil || *ep.NodeName != targetNode {
				continue
			}
			if addrs := ipv4Addrs(ep); len(addrs) > 0 {
				addr = addrs[0]
				break
			}
		}
		mu.Lock()
		defer mu.Unlock()
		if addr == "" {
			delete((*ips), key)
			return
		}
		(*ips)[key] = addr
		//log.Info(fmt.Sprintf("updated/added endpoint %s", addr))
	}

	_, err = endpointInformer.AddEventHandler(cache.ResourceEventHandlerFuncs{
		AddFunc: setEndpoint,
		UpdateFunc: func(oldObj, newObj interface{}) {
			setEndpoint(newObj)
		},
		DeleteFunc: func(obj interface{}) {
			slice, ok := obj.(*discoveryv1.EndpointSlice)
			if !ok {
				return
			}
			mu.Lock()
			delete((*ips), slice.Labels[discoveryv1.LabelServiceName]+".endpoints")
			//log.Info(fmt.Sprintf("removed endpoint %s", slice.Name))
			mu.Unlock()
		},
	})
	if err != nil {
		return err
	}

	stop := make(chan struct{})
	factory.Start(stop)
	cache.WaitForCacheSync(stop, podInformer.HasSynced, svcInformer.HasSynced, endpointInformer.HasSynced)

	return err
}

// update secret for node's public key, run after 5 minutes and have nodes ONLY update their key and no others

func UpdateSecret(client *kubernetes.Clientset, cfg *wg.Conf, privkey *wgtypes.Key) error {
	ctx := context.Background()
	secretName := fmt.Sprintf("%s-%s", SecretNameBase, os.Getenv("NODE_NAME"))

	// work out the public key once
	var pubKey string
	switch {
	case cfg != nil:
		pubKey = cfg.PrivateKey.PublicKey().String()
	case privkey != nil:
		pubKey = privkey.PublicKey().String()
	default:
		return fmt.Errorf("no key found")
	}

	secret, err := client.CoreV1().Secrets(NS).Get(ctx, secretName, metav1.GetOptions{})
	if apierrors.IsNotFound(err) {
		secret = &corev1.Secret{
			ObjectMeta: metav1.ObjectMeta{
				Name:      secretName,
				Namespace: NS,
			},
			Data: map[string][]byte{
				"pubKey": []byte(pubKey),
			},
		}
		_, err = client.CoreV1().Secrets(NS).Create(ctx, secret, metav1.CreateOptions{})
		return err
	}
	if err != nil {
		return err
	}

	if secret.Data == nil {
		secret.Data = make(map[string][]byte)
	}
	secret.Data["pubKey"] = []byte(pubKey)
	_, err = client.CoreV1().Secrets(NS).Update(ctx, secret, metav1.UpdateOptions{})
	return err
}

func isNodeReady(node *corev1.Node) bool {
	for _, condition := range node.Status.Conditions {
		if condition.Type == corev1.NodeReady {
			return condition.Status == corev1.ConditionTrue
		}
	}
	return false
}
func nodeEndpointIP(node *corev1.Node) net.IP {
	var internal net.IP
	for _, a := range node.Status.Addresses {
		switch a.Type {
		case corev1.NodeExternalIP:
			return net.ParseIP(a.Address) // prefer external
		case corev1.NodeInternalIP:
			internal = net.ParseIP(a.Address)
		}
	}
	return internal
}

func GetPeers(client *kubernetes.Clientset) (peers []wg.Peer, err error) {
	nodes_all, err := client.CoreV1().Nodes().List(context.Background(), metav1.ListOptions{LabelSelector: "dalgona/type!=metrics"})
	if err != nil {
		return
	}
	for _, node := range nodes_all.Items {
		if !isNodeReady(&node) || strings.ToLower(node.Name) == strings.ToLower(os.Getenv("NODE_NAME")) {
			continue
		}
		endpoint := nodeEndpointIP(&node)
		SecretName := fmt.Sprintf("%s-%s", SecretNameBase, node.Name)
		secret, err := client.CoreV1().Secrets(NS).Get(context.Background(), SecretName, metav1.GetOptions{})
		if err != nil {
			return nil, err
		}
		peerKey := secret.Data["pubKey"]
		pubKey, err := wg.ImportKey(peerKey)
		if err != nil {
			return nil, err
		}

		port, err := strconv.Atoi(os.Getenv("WG_PORT"))
		if err != nil {
			return nil, err
		}
		peer := wg.Peer{
			Endpoint:   &net.UDPAddr{IP: endpoint, Port: port},
			PublicKey:  pubKey,
			AllowedIPs: []string{node.Spec.PodCIDR},
		}
		peers = append(peers, peer)
	}

	return peers, nil
}

func MakePeerMap(client *kubernetes.Clientset) (peerMap map[string]wg.Peer, err error) {
	exclude := fmt.Sprintf("%s-%s", SecretNameBase, os.Getenv("NODE_NAME"))
	secrets, err := client.CoreV1().Secrets(NS).List(context.Background(), metav1.ListOptions{LabelSelector: "dalgona/type!=metrics"})
	peerMap = make(map[string]wg.Peer)
	if err != nil {
		return nil, err
	}
	for _, secret := range secrets.Items {
		if strings.ToLower(secret.Name) == strings.ToLower(exclude) {
			continue
		}
		var peer wg.Peer
		nodeName := strings.Replace(secret.Name, fmt.Sprintf("%s-", SecretNameBase), "", 1)
		node, err := client.CoreV1().Nodes().Get(context.Background(), nodeName, metav1.GetOptions{})
		if err != nil {
			log.Warn(err.Error())
			return nil, err
		}
		endpoint := nodeEndpointIP(node)
		port, err := strconv.Atoi(os.Getenv("WG_PORT"))
		if err != nil {
			log.Warn(err.Error())
			return nil, err
		}
		secretData := secret.Data["pubKey"]
		pubKey, err := wg.ImportKey(secretData)
		if err != nil {
			log.Warn(err.Error())
			return nil, err
		}
		peer = wg.Peer{
			Endpoint:   &net.UDPAddr{IP: endpoint, Port: port},
			PublicKey:  pubKey,
			AllowedIPs: []string{node.Spec.PodCIDR},
		}
		peerMap[secret.Name] = peer
	}
	return
}

func WatchKeyUpdates(client *kubernetes.Clientset, peerMap *map[string]wg.Peer, isUpdated *bool, mu *sync.RWMutex) (err error) {
	factory := informers.NewSharedInformerFactoryWithOptions(client, 1*time.Second, informers.WithNamespace(NS))
	exclude := fmt.Sprintf("%s-%s", SecretNameBase, os.Getenv("NODE_NAME"))
	informer := factory.Core().V1().Secrets().Informer()
	_, err = informer.AddEventHandler(
		cache.ResourceEventHandlerFuncs{
			UpdateFunc: func(oldObj, newObj interface{}) {
				secret := newObj.(*corev1.Secret)
				if strings.ToLower(secret.Name) == strings.ToLower(exclude) {
					return
				}
				secretData := secret.Data["pubKey"]
				pubKey, err := wg.ImportKey(secretData)
				if err != nil {
					log.Warn(err.Error())
					return
				}
				port, err := strconv.Atoi(os.Getenv("WG_PORT"))
				if err != nil {
					log.Warn(err.Error())
					return
				}
				nodeName := strings.Replace(secret.Name, fmt.Sprintf("%s-", SecretNameBase), "", 1)
				node, err := client.CoreV1().Nodes().Get(context.Background(), nodeName, metav1.GetOptions{})
				if err != nil {
					log.Warn(err.Error())
					return
				}
				endpoint := nodeEndpointIP(node)
				peer := wg.Peer{
					Endpoint:   &net.UDPAddr{IP: endpoint, Port: port},
					PublicKey:  pubKey,
					AllowedIPs: []string{node.Spec.PodCIDR},
				}
				mu.Lock()
				(*peerMap)[secret.Name] = peer
				*isUpdated = true
				mu.Unlock()
			},
		},
	)
	stop := make(chan struct{})
	factory.Start(stop)
	cache.WaitForCacheSync(stop, informer.HasSynced)

	return err
}
