/*
Copyright © 2021 NAME HERE <EMAIL ADDRESS>

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

	http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/
package get

import (
	"bytes"
	"cmp"
	"encoding/json"
	"fmt"
	"io"
	"regexp"
	"slices"
	"sort"
	"strings"
	"sync"

	goyaml "gopkg.in/yaml.v2"
	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	cliprint "k8s.io/cli-runtime/pkg/printers"
	"k8s.io/client-go/util/jsonpath"
	"k8s.io/klog/v2"
	"k8s.io/kube-aggregator/pkg/apis/apiregistration"
	"k8s.io/kubernetes/pkg/printers"
	"sigs.k8s.io/yaml"

	printersinternal "k8s.io/kubernetes/pkg/printers/internalversion"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	metav1beta1 "k8s.io/apimachinery/pkg/apis/meta/v1beta1"

	corev1 "k8s.io/api/core/v1"

	"os"

	"github.com/gmeghnag/omc/cmd/helpers"
	"github.com/gmeghnag/omc/pkg/deserializer"
	"github.com/gmeghnag/omc/pkg/mustgather"
	"github.com/gmeghnag/omc/pkg/tablegenerator"
	"github.com/gmeghnag/omc/types"
	"github.com/gmeghnag/omc/vars"

	_ "embed"

	"github.com/spf13/cobra"

	utilruntime "k8s.io/apimachinery/pkg/util/runtime"

	appsv1printer "github.com/openshift/openshift-apiserver/pkg/apps/printers/internalversion"
	authorizationprinters "github.com/openshift/openshift-apiserver/pkg/authorization/printers/internalversion"
	buildprinters "github.com/openshift/openshift-apiserver/pkg/build/printers/internalversion"
	imageprinters "github.com/openshift/openshift-apiserver/pkg/image/printers/internalversion"
	projectprinters "github.com/openshift/openshift-apiserver/pkg/project/printers/internalversion"
	quotaprinters "github.com/openshift/openshift-apiserver/pkg/quota/printers/internalversion"
	routeprinters "github.com/openshift/openshift-apiserver/pkg/route/printers/internalversion"
	securityprinters "github.com/openshift/openshift-apiserver/pkg/security/printers/internalversion"
	templateprinters "github.com/openshift/openshift-apiserver/pkg/template/printers/internalversion"
)

var jsonRegexp = regexp.MustCompile(`^\{\.?([^{}]+)\}$|^\.?([^{}]+)$`)

//go:embed known-resources.yaml
var yamlData []byte

// Flag binding targets. Cobra binds flags to variable addresses, so these
// stay as package vars. RunE copies them into an Options for Run.
var (
	labelSelectorFlag     string
	noHeadersFlag         bool
	sortByFlag            string
	showLabelsFlag        bool
	showManagedFieldsFlag bool
)

// state holds the per-invocation accumulator fields that handleObject and
// handleOutput build up as resources are read. Keeping these out of the vars
// package makes the get pipeline reentrant and is a precondition for any
// future concurrent producer/consumer in this command.
type state struct {
	opts             *Options
	output           bytes.Buffer
	table            metav1.Table
	currentKind      string
	lastKind         string
	unstructuredList types.UnstructuredList
	jsonPathList     types.JsonPathList
	// crds maps this call's resolved aliases to their CRDs for rendering. Private
	// to one Run, so the lock-free reads below are safe.
	crds map[string]apiextensionsv1.CustomResourceDefinition
	// jsonPathCache memoizes parsed custom-columns / printer-column templates
	// for the lifetime of this Run. Private to one Run (handleObject runs
	// sequentially within a Run), so no locking is needed.
	jsonPathCache map[string]*jsonpath.JSONPath
}

func newState(opts *Options) *state {
	return &state{
		opts:             opts,
		unstructuredList: types.UnstructuredList{Kind: "List", ApiVersion: "v1", Items: []unstructured.Unstructured{}},
		jsonPathList:     types.JsonPathList{Kind: "List", ApiVersion: "v1"},
		crds:             make(map[string]apiextensionsv1.CustomResourceDefinition),
		jsonPathCache:    make(map[string]*jsonpath.JSONPath),
	}
}

func (s *state) displayConfig() tablegenerator.DisplayConfig {
	return tablegenerator.DisplayConfig{
		Wide:           s.opts.Wide,
		ShowKind:       s.opts.ShowKind,
		ShowNamespace:  s.opts.ShowNamespace,
		ShowLabels:     s.opts.ShowLabels,
		Namespace:      s.opts.Namespace,
		Output:         s.opts.Output,
		RootPath:       s.opts.RootPath,
		TableGenerator: vars.TableGenerator,
		AliasToCrd:     s.crds,
		JSONPathCache:  s.jsonPathCache,
	}
}

var GetCmd = &cobra.Command{
	Use:          "get",
	Short:        "Get kubernetes/openshift object in tabular format or wide|yaml|json|jsonpath|custom-columns.",
	SilenceUsage: true,
	RunE: func(cmd *cobra.Command, args []string) error {
		if len(args) == 0 {
			return cmd.Help()
		}
		opts := Options{
			RootPath:          vars.MustGatherRootPath,
			RootPaths:         vars.MustGatherRootPaths,
			Namespace:         vars.Namespace,
			NamespaceExplicit: cmd.Root().PersistentFlags().Changed("namespace"),
			Output:            vars.OutputStringVar,
			LabelSelector:     labelSelectorFlag,
			NoHeaders:         noHeadersFlag,
			AllNamespaces:     vars.AllNamespaceBoolVar,
			ShowLabels:        showLabelsFlag,
			ShowManagedFields: showManagedFieldsFlag,
			SortBy:            sortByFlag,
			GetArgs:           make(map[string]map[string]struct{}),
		}
		return Run(cmd.OutOrStdout(), cmd.ErrOrStderr(), opts, args)
	},
}

func Run(stdout, stderr io.Writer, opts Options, args []string) error {
	if opts.GetArgs == nil {
		opts.GetArgs = make(map[string]map[string]struct{})
	}
	if opts.Output == "wide" {
		opts.Wide = true
	}
	if err := validateArgs(&opts, args); err != nil {
		return err
	}
	s := newState(&opts)
	for _, resource := range opts.GetArgsOrder {
		resourceNamePlural, resourceGroup, _, namespaced, err := kindGroupNamespaced(resource, s.opts.RootPath, s.crds)
		if err != nil {
			klog.V(1).ErrorS(err, "ERROR")
			return err
		}
		// namespaces and projects resources
		// are exceptions to must-gather resources structure
		switch {
		case resourceNamePlural == "namespaces" || resourceNamePlural == "projects":
			err = getNamespacesResources(s, opts.GetArgs[resourceNamePlural+"."+resourceGroup])
		case resourceNamePlural == "podnetworkconnectivitychecks":
			err = getPodNetworkConnectivityChecksResources(s, opts.GetArgs[resourceNamePlural+"."+resourceGroup])
		case namespaced:
			err = getNamespacedResources(s, resourceNamePlural, resourceGroup, opts.GetArgs[resourceNamePlural+"."+resourceGroup])
		default:
			err = getClusterScopedResources(s, resourceNamePlural, resourceGroup, opts.GetArgs[resourceNamePlural+"."+resourceGroup])
		}
		if err != nil {
			return err
		}
	}
	return s.handleOutput(stdout, stderr)
}

func init() {
	GetCmd.PersistentFlags().BoolVarP(&vars.AllNamespaceBoolVar, "all-namespaces", "A", false, "If present, list the requested object(s) across all namespaces.")
	GetCmd.PersistentFlags().BoolVar(&noHeadersFlag, "no-headers", false, "When using the default or custom-column output format, don't print headers (default print headers).")
	GetCmd.PersistentFlags().BoolVar(&showManagedFieldsFlag, "show-managed-fields", false, "If true, show the managedFields when printing objects in JSON or YAML format.")
	GetCmd.PersistentFlags().BoolVarP(&showLabelsFlag, "show-labels", "", false, "When printing, show all labels as the last column (default hide labels column)")
	GetCmd.PersistentFlags().StringVarP(&vars.OutputStringVar, "output", "o", "", "Output format. One of: json|yaml|wide|jsonpath|custom-columns=...")
	GetCmd.PersistentFlags().StringVarP(&labelSelectorFlag, "selector", "l", "", "selector (label query) to filter on, supports '=', '==', and '!='.(e.g. -l key1=value1,key2=value2)")
	GetCmd.PersistentFlags().StringVarP(&sortByFlag, "sort-by", "", "", "If non-empty, sort list types using this field specification. The field specification is expressed as a JSONPath expression (e.g. '{.metadata.name}').")
}

func init() {
	vars.KnownResources = make(map[string]map[string]interface{})
	err := goyaml.Unmarshal(yamlData, vars.KnownResources)
	if err != nil {
		fmt.Fprintf(os.Stderr, "%s", err.Error())
	}
	vars.Schema = runtime.NewScheme()
	schemeBuilder := runtime.SchemeBuilder{
		metav1beta1.AddMetaToScheme,
		corev1.AddToScheme,
		apiregistration.AddToScheme,
	}
	_ = addAdmissionRegistrationTypes(vars.Schema)
	_ = addApiextensionsTypes(vars.Schema)
	_ = addApiextensionsV1Beta1Types(vars.Schema)
	_ = addApiServerInternalTypes(vars.Schema)
	_ = addApiRegistrationTypes(vars.Schema)
	_ = addAppsTypes(vars.Schema)
	_ = addAppsV1Types(vars.Schema)
	_ = addAuthenticationTypes(vars.Schema)
	_ = addAuthorizationTypes(vars.Schema)
	_ = addAutoscalingV1Types(vars.Schema)
	_ = addAutoscalingV2Types(vars.Schema)
	_ = addBatchTypes(vars.Schema)
	_ = addBuildTypes(vars.Schema)
	_ = addCertificatesTypes(vars.Schema)
	_ = addConfigV1Types(vars.Schema)
	_ = addCoordinationTypes(vars.Schema)
	_ = addDiscoveryTypes(vars.Schema)
	_ = addEventsV1Types(vars.Schema)
	_ = addFlowControlTypes(vars.Schema)
	_ = addFlowControlV1B2Types(vars.Schema)
	_ = addFlowControlV1Types(vars.Schema)
	_ = addImageTypes(vars.Schema)
	_ = addNetworkingTypes(vars.Schema)
	_ = addNodeTypes(vars.Schema)
	_ = addPolicyV1Types(vars.Schema)
	_ = addPolicyV1B1Types(vars.Schema)
	_ = addProjectV1Types(vars.Schema)
	_ = addQuotaV1Types(vars.Schema)
	_ = addResourceV1A2Types(vars.Schema)
	_ = addResourceV1Types(vars.Schema)
	_ = addRouteV1Types(vars.Schema)
	_ = addRBACTypes(vars.Schema)
	_ = addSchedulingTypes(vars.Schema)
	_ = addSecurityV1Types(vars.Schema)
	_ = addStorageV1Types(vars.Schema)
	_ = addStorageV1B1Types(vars.Schema)
	_ = addTemplateV1Types(vars.Schema)
	_ = addOAuthV1Types(vars.Schema)
	_ = addMetrics(vars.Schema)
	_ = addUserV1Types(vars.Schema)
	utilruntime.Must(schemeBuilder.AddToScheme(vars.Schema))

	vars.TableGenerator = printers.NewTableGenerator()

	AddMissingHandlers(vars.TableGenerator)
	printersinternal.AddHandlers(vars.TableGenerator)
	buildprinters.AddBuildOpenShiftHandlers(vars.TableGenerator)
	appsv1printer.AddAppsOpenShiftHandlers(vars.TableGenerator)
	authorizationprinters.AddAuthorizationOpenShiftHandler(vars.TableGenerator)
	imageprinters.AddImageOpenShiftHandlers(vars.TableGenerator)
	projectprinters.AddProjectOpenShiftHandlers(vars.TableGenerator)
	quotaprinters.AddQuotaOpenShiftHandler(vars.TableGenerator)
	securityprinters.AddSecurityOpenShiftHandler(vars.TableGenerator)
	routeprinters.AddRouteOpenShiftHandlers(vars.TableGenerator)
	templateprinters.AddTemplateOpenShiftHandlers(vars.TableGenerator)
}

// emitItems optionally sorts items by the --sort-by jsonpath, filters them by
// the requested name set (empty set means "all"), and funnels each through
// handleObject. It is the common tail shared by every reader so the sort/filter
// semantics stay identical across storage layouts.
func (s *state) emitItems(items []unstructured.Unstructured, resources map[string]struct{}) error {
	if s.opts.SortBy != "" {
		items = sortResources(items, s.opts.SortBy)
	}
	for _, item := range items {
		if len(resources) > 0 {
			if _, ok := resources[item.GetName()]; !ok {
				continue
			}
		}
		if err := s.handleObject(item); err != nil {
			return err
		}
	}
	return nil
}

// namespaceReadConcurrency bounds how many namespaces are read in parallel for
// -A. Reading is I/O-bound (one or more file reads + YAML parse per namespace),
// so a small fixed pool overlaps latency - which dominates on networked
// must-gathers - without exhausting file descriptors.
const namespaceReadConcurrency = 8

// readNamespacedItems reads every object of the given resource in one namespace
// of one must-gather root and returns them unfiltered and unsorted. It only
// reads files and parses YAML - it touches no shared state and calls no
// handleObject - so it is safe to run concurrently for different namespaces and
// roots.
func (s *state) readNamespacedItems(rootPath, namespace, resourceNamePlural, resourceGroup string) ([]unstructured.Unstructured, error) {
	resourcesItemsPath := fmt.Sprintf("%s/namespaces/%s/%s/%s.yaml", rootPath, namespace, resourceGroup, resourceNamePlural)

	if resourceNamePlural == "pods" {
		// Pods have their own storage layouts (aggregated core/pods.yaml,
		// nested pods/<pod>/<pod>.yaml, flat core/pods/<pod>.yaml), and
		// helpers.PodObjects is the single place that knows all of them.
		objects, perr := helpers.PodObjects(fmt.Sprintf("%s/namespaces/%s", rootPath, namespace))
		if perr != nil {
			return nil, perr
		}
		items := make([]unstructured.Unstructured, 0, len(objects))
		for _, object := range objects {
			var podItem unstructured.Unstructured
			if err := yaml.Unmarshal(object.Data, &podItem); err != nil {
				return nil, fmt.Errorf("error unmarshaling %s: %w", object.Path, err)
			}
			if podItem.Object != nil {
				items = append(items, podItem)
			}
		}
		return items, nil
	}

	list := types.UnstructuredList{ApiVersion: "v1", Kind: "List"}
	if _file, err := os.ReadFile(resourcesItemsPath); err == nil { // aggregated <plural>.yaml list
		if uerr := yaml.Unmarshal(_file, &list); uerr != nil {
			return nil, fmt.Errorf("error unmarshaling %s: %w", resourcesItemsPath, uerr)
		}
		return list.Items, nil
	}

	// Custom resources stored one file per resource under <group>/<plural>/.
	resourceDir := fmt.Sprintf("%s/namespaces/%s/%s/%s", rootPath, namespace, resourceGroup, resourceNamePlural)
	if _, statErr := os.Stat(resourceDir); statErr != nil {
		return nil, nil
	}
	resourcesFiles, rErr := ReadDirForResources(resourceDir)
	if rErr != nil {
		klog.V(3).ErrorS(rErr, "Failed to read resources:")
	}
	var items []unstructured.Unstructured
	for _, f := range resourcesFiles {
		if f.IsDir() {
			klog.V(3).Infof(
				"skipping directory in path \"/namespaces/%s/%s/%s\": \"%s\"",
				namespace, resourceGroup, resourceNamePlural, f.Name(),
			)
			continue
		}
		resourceYamlPath := resourceDir + "/" + f.Name()
		_file, err := os.ReadFile(resourceYamlPath)
		if err != nil {
			return nil, fmt.Errorf("error reading %s: %w", resourceYamlPath, err)
		}
		item := unstructured.Unstructured{}
		if err := yaml.Unmarshal(_file, &item); err != nil {
			return nil, fmt.Errorf("error unmarshaling %s: %w", resourceYamlPath, err)
		}
		items = append(items, item)
	}
	return items, nil
}

// readNamespacesForRoot reads the given resource from every requested namespace
// of one must-gather root, concurrently for -A. Reads are pure; the result is
// ordered by namespace position so it is deterministic regardless of goroutine
// scheduling.
func (s *state) readNamespacesForRoot(rootPath string, namespaces []string, resourceNamePlural, resourceGroup string) ([]unstructured.Unstructured, error) {
	perNamespace := make([][]unstructured.Unstructured, len(namespaces))
	if len(namespaces) == 1 {
		items, err := s.readNamespacedItems(rootPath, namespaces[0], resourceNamePlural, resourceGroup)
		if err != nil {
			return nil, err
		}
		perNamespace[0] = items
	} else {
		var wg sync.WaitGroup
		sem := make(chan struct{}, namespaceReadConcurrency)
		errsByNs := make([]error, len(namespaces))
		for i, namespace := range namespaces {
			wg.Add(1)
			sem <- struct{}{}
			go func(i int, namespace string) {
				defer wg.Done()
				defer func() { <-sem }()
				perNamespace[i], errsByNs[i] = s.readNamespacedItems(rootPath, namespace, resourceNamePlural, resourceGroup)
			}(i, namespace)
		}
		wg.Wait()
		for _, err := range errsByNs {
			if err != nil {
				return nil, err
			}
		}
	}
	var items []unstructured.Unstructured
	for _, nsItems := range perNamespace {
		items = append(items, nsItems...)
	}
	return items, nil
}

func getNamespacedResources(s *state, resourceNamePlural string, resourceGroup string, resources map[string]struct{}) error {
	roots := s.opts.roots()
	if s.opts.AllNamespaces {
		s.opts.Namespace = ""
		s.opts.ShowNamespace = true
	}

	// Fan out across every must-gather root in recency order, then union. For
	// -A the namespace set is taken per root, since different captures may hold
	// different namespaces. Concatenating in recency order lets the uid-dedup
	// below keep the copy from the most recent must-gather.
	var allItems []unstructured.Unstructured
	for _, rootPath := range roots {
		var namespaces []string
		if s.opts.AllNamespaces {
			_namespaces, _ := ReadDirForResources(rootPath + "/namespaces/")
			for _, f := range _namespaces {
				namespaces = append(namespaces, f.Name())
			}
		} else {
			namespaces = []string{s.opts.Namespace}
		}
		items, err := s.readNamespacesForRoot(rootPath, namespaces, resourceNamePlural, resourceGroup)
		if err != nil {
			return err
		}
		allItems = append(allItems, items...)
	}
	if len(roots) > 1 {
		allItems = mustgather.DedupByUID(allItems)
	}
	// Single emission: --sort-by orders across all namespaces (and all
	// must-gathers), matching kubectl/oc.
	return s.emitItems(allItems, resources)
}

// readNamespacesItems reads the namespace objects of one must-gather root. When
// a name set is given only those namespace files are read; otherwise every
// namespace under namespaces/ is read. It is pure, so it can be called per root
// before merging.
func readNamespacesItems(rootPath string, resources map[string]struct{}) ([]unstructured.Unstructured, error) {
	var names []string
	if len(resources) > 0 {
		for namespace := range resources {
			names = append(names, namespace)
		}
	} else {
		_namespaces, _ := os.ReadDir(rootPath + "/namespaces/")
		for _, namespace := range _namespaces {
			names = append(names, namespace.Name())
		}
	}
	var items []unstructured.Unstructured
	for _, namespace := range names {
		resourceYamlPath := fmt.Sprintf("%s/namespaces/%s/%s.yaml", rootPath, namespace, namespace)
		_file, err := os.ReadFile(resourceYamlPath)
		if err != nil {
			continue
		}
		item := unstructured.Unstructured{}
		if err := yaml.Unmarshal(_file, &item); err != nil {
			return nil, fmt.Errorf("error unmarshaling %s: %w", resourceYamlPath, err)
		}
		items = append(items, item)
	}
	return items, nil
}

func getNamespacesResources(s *state, resources map[string]struct{}) error {
	roots := s.opts.roots()
	var allItems []unstructured.Unstructured
	for _, rootPath := range roots {
		items, err := readNamespacesItems(rootPath, resources)
		if err != nil {
			return err
		}
		allItems = append(allItems, items...)
	}
	if len(roots) > 1 {
		allItems = mustgather.DedupByUID(allItems)
	}
	return s.emitItems(allItems, resources)
}

// readClusterScopedItems reads every object of a cluster-scoped resource from
// one must-gather root, returning them unfiltered and unsorted. Objects live
// either in an aggregated <plural>.yaml list or one file per object under
// <group>/<plural>/ (where a file may itself hold a List). It is pure, so it is
// safe to call per root before merging.
func readClusterScopedItems(rootPath, resourceNamePlural, resourceGroup string) ([]unstructured.Unstructured, error) {
	resourcePath := fmt.Sprintf("%s/cluster-scoped-resources/%s/%s.yaml", rootPath, resourceGroup, resourceNamePlural)
	if _file, err := os.ReadFile(resourcePath); err == nil {
		list := types.UnstructuredList{ApiVersion: "v1", Kind: "List"}
		if uerr := yaml.Unmarshal(_file, &list); uerr != nil {
			return nil, fmt.Errorf("error unmarshaling %s: %w", resourcePath, uerr)
		}
		return list.Items, nil
	}

	resourceDir := fmt.Sprintf("%s/cluster-scoped-resources/%s/%s", rootPath, resourceGroup, resourceNamePlural)
	resourcesFiles, rErr := ReadDirForResources(resourceDir)
	if rErr != nil {
		klog.V(3).ErrorS(rErr, "Failed to read resources:")
		return nil, nil
	}
	var items []unstructured.Unstructured
	for _, f := range resourcesFiles {
		resourceYamlPath := resourceDir + "/" + f.Name()
		_file, err := os.ReadFile(resourceYamlPath)
		if err != nil {
			return nil, fmt.Errorf("error reading %s: %w", resourceYamlPath, err)
		}
		item := unstructured.Unstructured{}
		if err := yaml.Unmarshal(_file, &item); err != nil {
			return nil, fmt.Errorf("error unmarshaling %s: %w", resourceYamlPath, err)
		}
		if item.IsList() {
			var listItems types.UnstructuredList
			if err := yaml.Unmarshal(_file, &listItems); err != nil {
				return nil, fmt.Errorf("error unmarshaling list in %s: %w", resourceYamlPath, err)
			}
			items = append(items, listItems.Items...)
			continue
		}
		items = append(items, item)
	}
	return items, nil
}

func getClusterScopedResources(s *state, resourceNamePlural string, resourceGroup string, resources map[string]struct{}) error {
	roots := s.opts.roots()
	var allItems []unstructured.Unstructured
	for _, rootPath := range roots {
		items, err := readClusterScopedItems(rootPath, resourceNamePlural, resourceGroup)
		if err != nil {
			return err
		}
		allItems = append(allItems, items...)
	}
	if len(roots) > 1 {
		allItems = mustgather.DedupByUID(allItems)
	}
	return s.emitItems(allItems, resources)
}

func (s *state) handleObject(obj unstructured.Unstructured) error {
	if s.opts.Namespace != "" && obj.GetNamespace() != "" && s.opts.Namespace != obj.GetNamespace() {
		return nil
	}
	labelsOk, err := helpers.MatchLabelsFromMap(obj.GetLabels(), s.opts.LabelSelector)
	if err != nil {
		return fmt.Errorf("invalid label selector %q: %w", s.opts.LabelSelector, err)
	}
	if !labelsOk {
		return nil
	}
	s.lastKind = obj.GetKind()
	if s.opts.Output == "yaml" || s.opts.Output == "json" {
		if !s.opts.ShowManagedFields {
			obj.SetManagedFields(nil)
		}
		s.unstructuredList.Items = append(s.unstructuredList.Items, obj)
		return nil
	}
	if strings.HasPrefix(s.opts.Output, "jsonpath=") {
		if !s.opts.ShowManagedFields {
			obj.SetManagedFields(nil)
		}
		s.unstructuredList.Items = append(s.unstructuredList.Items, obj)
		s.jsonPathList.Items = append(s.jsonPathList.Items, obj.Object)
		return nil
	}
	if s.opts.Output == "name" {
		if obj.GetAPIVersion() == "v1" {
			s.output.WriteString(strings.ToLower(obj.GetKind()) + "/" + obj.GetName() + "\n")
		} else {
			s.output.WriteString(strings.ToLower(obj.GetKind()) + "." + strings.Split(obj.GetAPIVersion(), "/")[0] + "/" + obj.GetName() + "\n")
		}
		return nil
	}
	rawObject, err := yaml.Marshal(obj.Object)
	if err != nil {
		klog.V(1).ErrorS(err, err.Error())
		return err
	}
	klog.V(3).Info("INFO deserializing ", obj.GetKind(), " ", obj.GetName())
	var objectTable *metav1.Table
	cfg := s.displayConfig()
	if strings.HasPrefix(s.opts.Output, "custom-columns=") {
		objectTable, err = tablegenerator.CustomColumnsTable(&obj, cfg)
		if err != nil {
			klog.V(1).ErrorS(err, err.Error())
			return err
		}
	} else {
		_, ok := vars.KnownResources[strings.ToLower(obj.GetKind())]
		if ok {
			runtimeObjectType := deserializer.RuntimeObjectForGVK(obj.GroupVersionKind(), rawObject, vars.Schema)
			if err := yaml.Unmarshal(rawObject, runtimeObjectType); err != nil {
				klog.V(3).Info(err, err.Error())
			}
			objectTable, err = tablegenerator.InternalResourceTable(runtimeObjectType, &obj, cfg)
			if err != nil {
				klog.V(3).Info("INFO ", fmt.Sprintf("%s: %s, %s", err.Error(), obj.GetKind(), obj.GetAPIVersion()))
				klog.V(1).ErrorS(err, err.Error())
				return err
			}
		} else {
			objectTable, err = tablegenerator.GenerateCustomResourceTable(obj, cfg)
			if err != nil {
				klog.V(1).ErrorS(err, err.Error())
				return err
			}
		}
	}

	if s.currentKind == obj.GetObjectKind().GroupVersionKind().Kind {
		s.table.Rows = append(s.table.Rows, objectTable.Rows...)
	} else {
		// printo la tabella dell'oggetto precedente
		printer := cliprint.NewTablePrinter(cliprint.PrintOptions{NoHeaders: s.opts.NoHeaders, Wide: s.opts.Wide, WithNamespace: false, ShowLabels: false})
		err = printer.PrintObj(&s.table, &s.output)
		if err != nil {
			klog.V(1).ErrorS(err, err.Error())
			return err
		}
		if s.currentKind != "" {
			s.output.WriteByte('\n')
		}
		s.currentKind = obj.GetObjectKind().GroupVersionKind().Kind
		s.table = metav1.Table{ColumnDefinitions: objectTable.ColumnDefinitions, Rows: objectTable.Rows}
	}
	return nil
}

func (s *state) handleOutput(w io.Writer, errOut io.Writer) error {
	printer := cliprint.NewTablePrinter(cliprint.PrintOptions{NoHeaders: s.opts.NoHeaders, Wide: s.opts.Wide, WithNamespace: false, ShowLabels: false})
	_resources := make([]string, 0, len(s.opts.GetArgs))
	var includesClusterScoped bool
	for resource := range s.opts.GetArgs {
		_resources = append(_resources, resource)
		// if at least one resource is cluster-scoped, never include a namespace in the output if no resources are found of the kind
		_, _, _, namespaced, _ := kindGroupNamespaced(resource, s.opts.RootPath, s.crds)
		if !namespaced {
			includesClusterScoped = true
		}
	}
	sort.Strings(_resources)
	resources := strings.Join(_resources, ",")
	if s.opts.Output == "json" {
		if s.opts.SingleResource && len(s.unstructuredList.Items) == 1 {
			data, _ := json.MarshalIndent(s.unstructuredList.Items[0].Object, "", "  ")
			data = append(data, '\n')
			fmt.Fprintf(w, "%s", data)
		} else if !s.opts.SingleResource && len(s.unstructuredList.Items) > 0 {
			data, _ := json.MarshalIndent(s.unstructuredList, "", "  ")
			data = append(data, '\n')
			fmt.Fprintf(w, "%s", data)
		} else {
			if s.opts.Namespace != "" {
				fmt.Fprintf(errOut, "No resources %s found in %s namespace.\n", resources, s.opts.Namespace)
			} else {
				fmt.Fprintf(errOut, "No resources %s found.\n", resources)
			}
		}
	} else if strings.HasPrefix(s.opts.Output, "jsonpath=") {
		jsonPathTemplate, err := helpers.GetJsonTemplate(s.opts.Output)
		if err != nil {
			return err
		}
		if s.opts.SingleResource && len(s.unstructuredList.Items) == 1 {
			if err := helpers.ExecuteJsonPathTo(w, s.unstructuredList.Items[0].Object, jsonPathTemplate); err != nil {
				return err
			}
		} else if !s.opts.SingleResource && len(s.unstructuredList.Items) > 0 {
			if err := helpers.ExecuteJsonPathTo(w, s.jsonPathList, jsonPathTemplate); err != nil {
				return err
			}
		} else {
			if s.opts.Namespace != "" {
				fmt.Fprintf(errOut, "No resources %s found in %s namespace.\n", resources, s.opts.Namespace)
			} else {
				fmt.Fprintf(errOut, "No resources %s found.\n", resources)
			}
		}
	} else if s.opts.Output == "yaml" {
		if s.opts.SingleResource && len(s.unstructuredList.Items) == 1 {
			data, _ := yaml.Marshal(s.unstructuredList.Items[0].Object)
			fmt.Fprintf(w, "%s", data)
		} else if len(s.unstructuredList.Items) > 0 {
			data, _ := yaml.Marshal(s.unstructuredList)
			fmt.Fprintf(w, "%s", data)
		} else {
			if s.opts.Namespace != "" {
				fmt.Fprintf(errOut, "No resources %s found in %s namespace.\n", resources, s.opts.Namespace)
			} else {
				fmt.Fprintf(errOut, "No resources %s found.\n", resources)
			}
		}
	} else {
		if s.lastKind == s.currentKind {
			if err := printer.PrintObj(&s.table, &s.output); err != nil {
				return fmt.Errorf("error printing table: %w", err)
			}
			s.table = metav1.Table{}
		}
		if s.output.Len() == 0 {
			// never print the (default/current) namespace if at least one cluster-scoped resource is requested
			if s.opts.Namespace == "" || includesClusterScoped {
				fmt.Fprintf(errOut, "No resources %s found.\n", resources)
			} else {
				fmt.Fprintf(errOut, "No resources %s found in %s namespace.\n", resources, s.opts.Namespace)
			}
		} else {
			s.output.WriteTo(w)
		}
	}
	return nil
}

// podNetworkConnectivityChecksDefaultNamespace is where network diagnostics checks are normally installed.
const podNetworkConnectivityChecksDefaultNamespace = "openshift-network-diagnostics"

func getPodNetworkConnectivityChecksResources(s *state, resources map[string]struct{}) error {
	// PodNetworkConnectivityChecks live in a single aggregated file rather than
	// under namespaces/, so default the namespace filter to where they normally
	// reside (openshift-network-diagnostics) unless the user asked for all
	// namespaces or explicitly set one.
	if s.opts.AllNamespaces {
		s.opts.Namespace = ""
		s.opts.ShowNamespace = true
	} else if !s.opts.NamespaceExplicit {
		s.opts.Namespace = podNetworkConnectivityChecksDefaultNamespace
	}
	var allItems []unstructured.Unstructured
	roots := s.opts.roots()
	for _, rootPath := range roots {
		resourcesYamlPath := rootPath + "/pod_network_connectivity_check/podnetworkconnectivitychecks.yaml"
		_file, err := os.ReadFile(resourcesYamlPath)
		if err != nil {
			continue
		}
		UnstructuredItems := types.UnstructuredList{ApiVersion: "v1", Kind: "List"}
		if err := yaml.Unmarshal(_file, &UnstructuredItems); err != nil {
			return fmt.Errorf("error unmarshaling %s: %w", resourcesYamlPath, err)
		}
		allItems = append(allItems, UnstructuredItems.Items...)
	}
	if len(roots) > 1 {
		allItems = mustgather.DedupByUID(allItems)
	}
	return s.emitItems(allItems, resources)
}

func sortResources(list []unstructured.Unstructured, sortBy string) []unstructured.Unstructured {
	if sortBy == "" {
		// no need to sort. Return original list
		return list
	}

	// relaxed jsonpath like kubectl/oc
	submatches := jsonRegexp.FindStringSubmatch(sortBy)
	if submatches == nil {
		klog.V(3).Info("Failed to identify relaxed jsonpath, skipping")
		return list
	}
	if len(submatches) != 3 {
		klog.V(3).Info("unexpected submatch list: ", submatches)
		return list
	}
	if len(submatches[1]) != 0 {
		sortBy = submatches[1]
	} else {
		sortBy = submatches[2]
	}
	sortBy = fmt.Sprintf("{.%s}", sortBy)

	jpath := jsonpath.New("out")
	jpath.AllowMissingKeys(false)
	jpath.EnableJSONOutput(true)
	jpath.Parse(sortBy)

	// Look up each item's field once rather than on every comparison.
	type sortItem struct {
		obj   unstructured.Unstructured
		text  string      // the field rendered as JSON
		value interface{} // the first value found, for comparing numbers and quantities
		ok    bool
	}
	items := make([]sortItem, len(list))
	for i, obj := range list {
		items[i].obj = obj
		buf := new(bytes.Buffer)
		if err := jpath.Execute(buf, obj.UnstructuredContent()); err != nil {
			klog.V(3).ErrorS(fmt.Errorf("field %s not found in object %s/%s", sortBy, obj.GetKind(), obj.GetName()), "jsonpath error")
			continue
		}
		items[i].text = buf.String()
		results, err := jpath.FindResults(obj.UnstructuredContent())
		if err == nil && len(results) > 0 && len(results[0]) > 0 && results[0][0].IsValid() {
			items[i].value = results[0][0].Interface()
		}
		items[i].ok = true
	}

	// Stable, so objects with equal values keep the order they were read in.
	slices.SortStableFunc(items, func(a, b sortItem) int {
		// Like kubectl, objects without the field come first.
		switch {
		case !a.ok && !b.ok:
			return 0
		case !a.ok:
			return -1
		case !b.ok:
			return 1
		}
		if c, ok := compareValues(a.value, b.value); ok {
			return c
		}
		return strings.Compare(a.text, b.text)
	})

	newlist := make([]unstructured.Unstructured, len(items))
	for i, item := range items {
		newlist[i] = item.obj
	}
	return newlist
}

// compareValues compares two sort values the way kubectl does: numbers by
// value, and strings that both parse as resource quantities (e.g. "10Gi") by
// amount. It returns false for anything else, which is compared as text.
func compareValues(a, b interface{}) (int, bool) {
	// Two integers are compared as integers: above 2^53 a float64 cannot tell
	// neighbouring values apart.
	if ai, ok := a.(int64); ok {
		if bi, ok := b.(int64); ok {
			return cmp.Compare(ai, bi), true
		}
	}
	if af, ok := toFloat(a); ok {
		if bf, ok := toFloat(b); ok {
			return cmp.Compare(af, bf), true
		}
	}
	as, aIsString := a.(string)
	bs, bIsString := b.(string)
	if aIsString && bIsString {
		aq, aErr := resource.ParseQuantity(as)
		bq, bErr := resource.ParseQuantity(bs)
		if aErr == nil && bErr == nil {
			return aq.Cmp(bq), true
		}
	}
	return 0, false
}

// toFloat returns v as a float64 if it is a JSON number. Decoded must-gather
// objects hold integers as int64 and other numbers as float64.
func toFloat(v interface{}) (float64, bool) {
	switch n := v.(type) {
	case int64:
		return float64(n), true
	case float64:
		return n, true
	}
	return 0, false
}
