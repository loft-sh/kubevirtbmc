package redfish

import (
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/http/httptest"
	"os"
	"regexp"
	"slices"
	"sort"
	"strings"
	"testing"

	"github.com/gorilla/mux"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"

	"kubevirt.io/kubevirtbmc/pkg/generated/redfish/server"
	"kubevirt.io/kubevirtbmc/pkg/resourcemanager"
)

const serviceRootPath = "/redfish/v1"

// A Redfish client is only told where the service root is. Everything else it
// reaches by following the references it is handed, so a resource that answers
// but that nothing references does not exist for it, and a reference to a
// resource that does not answer reads as a broken BMC.
//
// Both tests walk the emulator the way such a client does, over the route table
// the emulator really serves.

func TestEmulator_AnswersEveryReference(t *testing.T) {
	router := emulatedMachineRouter(t)

	// The manager references these and nothing serves them. Serving one, or
	// dropping its reference, changes what a client finds on the manager.
	manager := "/redfish/v1/Managers/" + resourcemanager.DefaultManagerId
	notServed := []string{
		manager + "/LogServices",
		manager + "/SerialInterfaces",
		manager + "/Oem/Dell/DelliDRACCard/" + resourcemanager.DefaultManagerId + "-1_0x23_IDRACinfo",
	}

	var broken []string
	for path, status := range walkReferences(t, router) {
		if status != http.StatusOK && !slices.Contains(notServed, path) {
			broken = append(broken, path)
		}
	}
	sort.Strings(broken)

	assert.Empty(t, broken, "referenced from a resource, and does not answer 200")
}

func TestEmulator_ReferencesEveryResource(t *testing.T) {
	router := emulatedMachineRouter(t)
	reached := walkReferences(t, router)

	// A route names its resources with variables. The values the walk came
	// across are the ones this machine has, so they are what the other routes
	// are tried with.
	known := map[string]map[string]bool{}
	for path, status := range reached {
		if status != http.StatusOK {
			continue
		}
		var match mux.RouteMatch
		if !router.Match(httptest.NewRequest(http.MethodGet, path, nil), &match) {
			continue
		}
		for name, value := range match.Vars {
			name = strings.ToLower(name)
			if known[name] == nil {
				known[name] = map[string]bool{}
			}
			known[name][value] = true
		}
	}

	// Dell references neither, and its clients build both addresses from the
	// manager's: see dell_oem.go and dell_jobs.go.
	builtByClients := []string{
		fmt.Sprintf(dellStandardAttributesPathTemplate, resourcemanager.DefaultManagerId),
		fmt.Sprintf(dellJobServicePathTemplate, resourcemanager.DefaultManagerId),
	}

	var unreferenced []string
	require.NoError(t, router.Walk(func(route *mux.Route, _ *mux.Router, _ []*mux.Route) error {
		template, err := route.GetPathTemplate()
		if err != nil || !strings.HasPrefix(template, serviceRootPath) {
			return nil
		}
		if methods, err := route.GetMethods(); err != nil || !slices.Contains(methods, http.MethodGet) {
			return nil
		}
		for _, path := range expand(template, known) {
			if _, wasReached := reached[path]; wasReached || slices.Contains(builtByClients, path) {
				continue
			}
			if status, _ := get(t, router, path); status == http.StatusOK {
				unreferenced = append(unreferenced, path)
			}
		}
		return nil
	}))
	sort.Strings(unreferenced)

	assert.Empty(t, unreferenced, "answers 200, and no resource references it")
}

// emulatedMachineRouter is the emulator's route table in front of a machine
// that has one of everything the emulator can describe.
func emulatedMachineRouter(t *testing.T) *mux.Router {
	t.Helper()

	machine := resourcemanager.NewMockResourceManager(gomock.NewController(t))
	machine.EXPECT().GetComputerSystem().Return(resourcemanager.NewComputerSystem(
		"1", "vm", "serial", "11111111-1111-1111-1111-111111111111",
		server.RESOURCEPOWERSTATE_ON, server.COMPUTERSYSTEMV1220BOOTSOURCEOVERRIDEMODE_UEFI,
	), nil).AnyTimes()
	machine.EXPECT().GetManager().Return(resourcemanager.NewManager(
		resourcemanager.DefaultManagerId, "Manager", "22222222-2222-2222-2222-222222222222",
	), nil).AnyTimes()
	machine.EXPECT().GetVirtualMedia().Return(resourcemanager.NewVirtualMedia("cdrom", "cdrom"), nil).AnyTimes()
	machine.EXPECT().GetEthernetInterfaces().Return(managerIfaces(), nil).AnyTimes()
	machine.EXPECT().GetPowerStatus().Return(true, nil).AnyTimes()

	// The generated router logs every request, and the walks make thousands.
	log.SetOutput(io.Discard)
	t.Cleanup(func() { log.SetOutput(os.Stderr) })

	return newRouter(testUsername, testPassword, machine)
}

// walkReferences starts at the service root and follows every reference it is
// handed. It returns the status of each resource it asked for.
func walkReferences(t *testing.T, router *mux.Router) map[string]int {
	t.Helper()

	statuses := map[string]int{}
	queue := []string{serviceRootPath}
	for len(queue) > 0 {
		path := queue[0]
		queue = queue[1:]
		if _, asked := statuses[path]; asked {
			continue
		}

		status, body := get(t, router, path)
		statuses[path] = status
		if status != http.StatusOK {
			continue
		}

		var document any
		require.NoError(t, json.Unmarshal(body, &document), "%s does not answer with JSON", path)
		queue = references(document, queue)
	}

	return statuses
}

// references appends every resource a document points at.
func references(document any, found []string) []string {
	switch value := document.(type) {
	case map[string]any:
		for key, member := range value {
			if target, isString := member.(string); isString && key == "@odata.id" {
				// A fragment points inside the resource the path names.
				target, _, _ = strings.Cut(target, "#")
				if target = strings.TrimRight(target, "/"); strings.HasPrefix(target, serviceRootPath) {
					found = append(found, target)
				}
				continue
			}
			found = references(member, found)
		}
	case []any:
		for _, member := range value {
			found = references(member, found)
		}
	}

	return found
}

var routeVariable = regexp.MustCompile(`\{([^}:]+)(:[^}]*)?\}`)

// expand fills a route's variables with every combination of the known values.
// A route with a variable nothing is known for cannot be asked, and expands to
// nothing.
func expand(template string, known map[string]map[string]bool) []string {
	variable := routeVariable.FindStringSubmatchIndex(template)
	if variable == nil {
		return []string{template}
	}

	var paths []string
	for value := range known[strings.ToLower(template[variable[2]:variable[3]])] {
		paths = append(paths, expand(template[:variable[0]]+value+template[variable[1]:], known)...)
	}

	return paths
}

func get(t *testing.T, router *mux.Router, path string) (int, []byte) {
	t.Helper()

	request := httptest.NewRequest(http.MethodGet, path, nil)
	request.SetBasicAuth(testUsername, testPassword)
	recorder := httptest.NewRecorder()
	router.ServeHTTP(recorder, request)

	return recorder.Code, recorder.Body.Bytes()
}
