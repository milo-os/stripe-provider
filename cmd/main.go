// SPDX-License-Identifier: AGPL-3.0-only

// Command stripe-provider runs the Stripe payment provider controllers
// and webhook server.
package main

import (
	"flag"
	"fmt"
	"net"
	"os"
	"time"

	_ "k8s.io/client-go/plugin/pkg/client/auth"

	"k8s.io/apimachinery/pkg/runtime"
	utilruntime "k8s.io/apimachinery/pkg/util/runtime"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"k8s.io/client-go/rest"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/config"
	"sigs.k8s.io/controller-runtime/pkg/healthz"
	"sigs.k8s.io/controller-runtime/pkg/log/zap"
	metricsserver "sigs.k8s.io/controller-runtime/pkg/metrics/server"
	"sigs.k8s.io/controller-runtime/pkg/webhook"

	billingv1alpha1 "go.miloapis.com/billing/api/v1alpha1"
	stripev1alpha1 "go.miloapis.com/stripe-provider/api/v1alpha1"
	"go.miloapis.com/stripe-provider/internal/controller"
	stripewebhook "go.miloapis.com/stripe-provider/internal/webhook"
)

var (
	scheme   = runtime.NewScheme()
	setupLog = ctrl.Log.WithName("setup")
)

func init() {
	utilruntime.Must(clientgoscheme.AddToScheme(scheme))
	utilruntime.Must(billingv1alpha1.AddToScheme(scheme))
	utilruntime.Must(stripev1alpha1.AddToScheme(scheme))
}

func main() {
	var (
		metricsAddr        string
		probeAddr          string
		enableLeader       bool
		leaderNS           string
		providerName       string
		providerConfigName string
		webhookPort        int
		webhookCertDir     string
		keepOpenMeterInv   bool
	)
	flag.StringVar(&metricsAddr, "metrics-bind-address", ":8080", "Prometheus metrics address.")
	flag.StringVar(&probeAddr, "health-probe-bind-address", ":8081", "Health/readiness probe address.")
	flag.BoolVar(&enableLeader, "leader-elect", false, "Enable leader election.")
	flag.StringVar(&leaderNS, "leader-elect-namespace", "", "Namespace for leader election.")
	flag.StringVar(&providerName, "provider-name", "stripe", "Value of PaymentMethodClass.spec.provider this controller claims.")
	flag.StringVar(&providerConfigName, "provider-config", "default", "Name of the cluster-scoped StripeProviderConfig the controllers + webhook use.")
	flag.IntVar(&webhookPort, "webhook-port", 9443, "Port for the controller-runtime webhook server (hosts the Stripe webhook receiver).")
	flag.StringVar(&webhookCertDir, "webhook-cert-dir", "", "Directory holding the webhook TLS cert + key (tls.crt / tls.key). When empty, controller-runtime falls back to the default /tmp/k8s-webhook-server/serving-certs.")

	flag.BoolVar(&keepOpenMeterInv, "keep-openmeter-invoices", false, "Keep the Invoices openmeter-provider made for OpenMeter's invoices in step with Stripe. Turn on once openmeter-provider no longer keeps them: run together, the two would undo each other's writes.")

	zapOpts := zap.Options{Development: true}
	zapOpts.BindFlags(flag.CommandLine)
	flag.Parse()
	ctrl.SetLogger(zap.New(zap.UseFlagOptions(&zapOpts)))

	webhookOpts := webhook.Options{Port: webhookPort}
	if webhookCertDir != "" {
		webhookOpts.CertDir = webhookCertDir
	}

	cfg := ctrl.GetConfigOrDie()

	mgr, err := ctrl.NewManager(cfg, ctrl.Options{
		Scheme:                        scheme,
		Metrics:                       metricsserver.Options{BindAddress: metricsAddr},
		HealthProbeBindAddress:        probeAddr,
		LeaderElection:                enableLeader,
		LeaderElectionID:              "stripe.billing.miloapis.com",
		LeaderElectionNamespace:       leaderNS,
		LeaderElectionConfig:          leaderElectionRestConfig(cfg),
		LeaderElectionReleaseOnCancel: true,
		WebhookServer:                 webhook.NewServer(webhookOpts),
		Controller:                    config.Controller{ReconciliationTimeout: reconcileTimeout},
	})
	if err != nil {
		setupLog.Error(err, "unable to start manager")
		os.Exit(1)
	}

	if err = (&controller.PaymentMethodWatcher{ProviderName: providerName}).SetupWithManager(mgr); err != nil {
		setupLog.Error(err, "unable to create controller", "name", "PaymentMethodWatcher")
		os.Exit(1)
	}
	// One StripeCustomers for every reconciler that writes StripeCustomer
	// status: it serializes creating an account's Stripe Customer, and
	// handing out its customer number, between them.
	customers := controller.NewStripeCustomers(mgr.GetClient(), mgr.GetAPIReader())
	if err = (&controller.StripePaymentMethodReconciler{ProviderConfigName: providerConfigName, Customers: customers}).SetupWithManager(mgr); err != nil {
		setupLog.Error(err, "unable to create controller", "name", "StripePaymentMethod")
		os.Exit(1)
	}
	if err = (&controller.BillingAccountReconciler{ProviderConfigName: providerConfigName, Customers: customers}).SetupWithManager(mgr); err != nil {
		setupLog.Error(err, "unable to create controller", "name", "BillingAccount")
		os.Exit(1)
	}
	// Each Stripe customer's balance and the changes to it, for the
	// account ledger.
	if err = (&controller.StripeCustomerBalanceReconciler{ProviderConfigName: providerConfigName}).SetupWithManager(mgr); err != nil {
		setupLog.Error(err, "unable to create controller", "name", "StripeCustomerBalance")
		os.Exit(1)
	}
	if err = (&controller.StripeProviderConfigReconciler{}).SetupWithManager(mgr); err != nil {
		setupLog.Error(err, "unable to create controller", "name", "StripeProviderConfig")
		os.Exit(1)
	}
	// Stripe Products for the catalog: one per SKU, so invoice lines can
	// name what was sold.
	if err = (&controller.ServicePricingProductReconciler{}).SetupWithManager(mgr); err != nil {
		setupLog.Error(err, "unable to create controller", "name", "ServicePricingProduct")
		os.Exit(1)
	}
	if err = (&controller.StripeProductReconciler{ProviderConfigName: providerConfigName}).SetupWithManager(mgr); err != nil {
		setupLog.Error(err, "unable to create controller", "name", "StripeProduct")
		os.Exit(1)
	}
	// The addresses charges taxed at their facility are taxed at.
	if err = (&controller.StripeTaxLocationReconciler{ProviderConfigName: providerConfigName}).SetupWithManager(mgr); err != nil {
		setupLog.Error(err, "unable to create controller", "name", "StripeTaxLocation")
		os.Exit(1)
	}
	// Invoice previews from Stripe, with tax: a preview, or a draft for
	// staff to open in the dashboard.
	if err = (&controller.StripeInvoiceReconciler{ProviderConfigName: providerConfigName, Customers: customers}).SetupWithManager(mgr); err != nil {
		setupLog.Error(err, "unable to create controller", "name", "StripeInvoice")
		os.Exit(1)
	}
	// The invoices billing builds, written to Stripe through a
	// StripeInvoice each.
	if err = (&controller.BillingInvoiceReconciler{ProviderConfigName: providerConfigName}).SetupWithManager(mgr); err != nil {
		setupLog.Error(err, "unable to create controller", "name", "BillingInvoice")
		os.Exit(1)
	}
	// The invoices made in Stripe rather than by billing, such as those
	// staff create there, kept in step with an Invoice each.
	if err = (&controller.StripeMadeInvoiceReconciler{ProviderConfigName: providerConfigName, KeepOpenMeterInvoices: keepOpenMeterInv}).SetupWithManager(mgr); err != nil {
		setupLog.Error(err, "unable to create controller", "name", "StripeMadeInvoice")
		os.Exit(1)
	}
	// What the separate invoices staff are preparing would come to, with
	// tax.
	if err = (&controller.InvoiceDraftPreviewReconciler{ProviderConfigName: providerConfigName}).SetupWithManager(mgr); err != nil {
		setupLog.Error(err, "unable to create controller", "name", "InvoiceDraftPreview")
		os.Exit(1)
	}
	// And what an account's next invoice would, for staff who ask.
	if err = (&controller.InvoiceRequestPreviewReconciler{ProviderConfigName: providerConfigName}).SetupWithManager(mgr); err != nil {
		setupLog.Error(err, "unable to create controller", "name", "InvoiceRequestPreview")
		os.Exit(1)
	}

	// Register the Stripe webhook on the manager's shared webhook
	// server (port webhookPort, TLS via webhookCertDir). Public
	// ingress should front this with a TLS-terminated route.
	stripeHook := stripewebhook.NewStripeWebhook(mgr.GetClient(), providerConfigName)
	if err := stripeHook.SetupWithManager(mgr); err != nil {
		setupLog.Error(err, "unable to register stripe webhook")
		os.Exit(1)
	}

	if err := mgr.AddHealthzCheck("healthz", healthz.Ping); err != nil {
		setupLog.Error(err, "unable to set up health check")
		os.Exit(1)
	}
	milo := newMiloCheck(mgr.GetAPIReader(), providerConfigName)
	if err := mgr.Add(milo); err != nil {
		setupLog.Error(err, "unable to start Milo health check")
		os.Exit(1)
	}
	if err := mgr.AddHealthzCheck("milo", milo.Check); err != nil {
		setupLog.Error(err, "unable to set up Milo health check")
		os.Exit(1)
	}
	if err := mgr.AddReadyzCheck("readyz", healthz.Ping); err != nil {
		setupLog.Error(err, "unable to set up ready check")
		os.Exit(1)
	}

	setupLog.Info(fmt.Sprintf("starting stripe-provider (provider=%s, providerConfig=%s, webhookPort=%d)", providerName, providerConfigName, webhookPort))
	if err := mgr.Start(ctrl.SetupSignalHandler()); err != nil {
		setupLog.Error(err, "manager exited")
		os.Exit(1)
	}
}

const (
	leaderElectionQPS   = 5
	leaderElectionBurst = 10
)

func leaderElectionRestConfig(base *rest.Config) *rest.Config {
	cfg := rest.CopyConfig(base)
	cfg.RateLimiter = nil
	cfg.QPS = leaderElectionQPS
	cfg.Burst = leaderElectionBurst
	cfg.Dial = (&net.Dialer{
		Timeout:   30 * time.Second,
		KeepAlive: 30 * time.Second,
	}).DialContext
	return cfg
}
