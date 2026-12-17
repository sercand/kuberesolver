package kuberesolver

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"strings"
	"sync"
	"time"

	"google.golang.org/grpc/grpclog"
)

const (
	serviceAccountToken     = "/var/run/secrets/kubernetes.io/serviceaccount/token"
	serviceAccountCACert    = "/var/run/secrets/kubernetes.io/serviceaccount/ca.crt"
	kubernetesNamespaceFile = "/var/run/secrets/kubernetes.io/serviceaccount/namespace"
	defaultNamespace        = "default"
	tokenRefreshPeriod      = time.Minute
)

// K8sClient is minimal kubernetes client interface
type K8sClient interface {
	Do(req *http.Request) (*http.Response, error)
	GetRequest(url string) (*http.Request, error)
	Host() string
}

type k8sClient struct {
	host       string
	httpClient *http.Client

	tokenFile   string
	tokenLck    sync.Mutex
	token       string
	tokenReadAt time.Time
}

func (kc *k8sClient) GetRequest(url string) (*http.Request, error) {
	if !strings.HasPrefix(url, kc.host) {
		url = fmt.Sprintf("%s/%s", kc.host, url)
	}

	req, err := http.NewRequest("GET", url, nil)
	if err != nil {
		return nil, err
	}

	if token := kc.currentToken(); len(token) > 0 {
		req.Header.Set("Authorization", "Bearer "+token)
	}

	return req, nil
}

func (kc *k8sClient) currentToken() string {
	kc.tokenLck.Lock()
	defer kc.tokenLck.Unlock()

	if kc.tokenFile == "" || time.Since(kc.tokenReadAt) < tokenRefreshPeriod {
		return kc.token
	}

	kc.tokenReadAt = time.Now()

	token, err := readToken(kc.tokenFile)
	if err != nil {
		grpclog.Warningf("kuberesolver: failed to refresh service account token, keeping the cached one: %v", err)

		return kc.token
	}

	kc.token = token

	return kc.token
}

func readToken(path string) (string, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return "", err
	}

	token := strings.TrimSpace(string(b))
	if token == "" {
		return "", fmt.Errorf("service account token file %s is empty", path)
	}

	return token, nil
}

func (kc *k8sClient) Do(req *http.Request) (*http.Response, error) {
	return kc.httpClient.Do(req)
}

func (kc *k8sClient) Host() string {
	return kc.host
}

// NewInClusterK8sClient creates K8sClient if it is inside Kubernetes
func NewInClusterK8sClient() (K8sClient, error) {
	host, port := os.Getenv("KUBERNETES_SERVICE_HOST"), os.Getenv("KUBERNETES_SERVICE_PORT")
	if len(host) == 0 || len(port) == 0 {
		return nil, fmt.Errorf("unable to load in-cluster configuration, KUBERNETES_SERVICE_HOST and KUBERNETES_SERVICE_PORT must be defined")
	}

	token, err := readToken(serviceAccountToken)
	if err != nil {
		return nil, err
	}

	ca, err := os.ReadFile(serviceAccountCACert)
	if err != nil {
		return nil, err
	}

	certPool := x509.NewCertPool()
	certPool.AppendCertsFromPEM(ca)
	transport := &http.Transport{TLSClientConfig: &tls.Config{
		MinVersion: tls.VersionTLS10,
		RootCAs:    certPool,
	}}
	httpClient := &http.Client{Transport: transport, Timeout: time.Nanosecond * 0}

	return &k8sClient{
		host:        "https://" + net.JoinHostPort(host, port),
		httpClient:  httpClient,
		tokenFile:   serviceAccountToken,
		token:       token,
		tokenReadAt: time.Now(),
	}, nil
}

// NewInsecureK8sClient creates an insecure k8s client which is suitable
// to connect kubernetes api behind proxy
func NewInsecureK8sClient(apiURL string) K8sClient {
	return &k8sClient{
		host:       apiURL,
		httpClient: http.DefaultClient,
	}
}

func getEndpointSliceList(client K8sClient, namespace, targetName string) (EndpointSliceList, error) {
	u, err := url.Parse(fmt.Sprintf("%s/apis/discovery.k8s.io/v1/namespaces/%s/endpointslices?labelSelector=kubernetes.io/service-name=%s",
		client.Host(), namespace, targetName))
	if err != nil {
		return EndpointSliceList{}, err
	}

	req, err := client.GetRequest(u.String())
	if err != nil {
		return EndpointSliceList{}, err
	}

	resp, err := client.Do(req)
	if err != nil {
		return EndpointSliceList{}, err
	}
	defer func(Body io.ReadCloser) {
		_ = Body.Close()
	}(resp.Body)

	if resp.StatusCode != http.StatusOK {
		return EndpointSliceList{}, fmt.Errorf("invalid response code %d for service %s in namespace %s", resp.StatusCode, targetName, namespace)
	}

	result := EndpointSliceList{}
	err = json.NewDecoder(resp.Body).Decode(&result)

	return result, err
}

func watchEndpointSlice(ctx context.Context, client K8sClient, namespace, targetName string) (watchInterface, error) {
	u, err := url.Parse(fmt.Sprintf("%s/apis/discovery.k8s.io/v1/watch/namespaces/%s/endpointslices?labelSelector=kubernetes.io/service-name=%s",
		client.Host(), namespace, targetName))
	if err != nil {
		return nil, err
	}

	req, err := client.GetRequest(u.String())
	if err != nil {
		return nil, err
	}

	req = req.WithContext(ctx)

	resp, err := client.Do(req)
	if err != nil {
		return nil, err
	}

	if resp.StatusCode != http.StatusOK {
		defer func(Body io.ReadCloser) {
			_ = Body.Close()
		}(resp.Body)

		return nil, fmt.Errorf("invalid response code %d for service %s in namespace %s", resp.StatusCode, targetName, namespace)
	}

	return newStreamWatcher(resp.Body), nil
}

func getCurrentNamespaceOrDefault() string {
	ns, err := os.ReadFile(kubernetesNamespaceFile)
	if err != nil {
		return defaultNamespace
	}

	return string(ns)
}
