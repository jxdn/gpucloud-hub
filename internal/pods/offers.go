// Package pods holds the pure logic of GPU pods (spec 13 §5.3): the offers
// computed from the clusters' inventories, and where a new pod fits and how
// much CPU and memory it gets. No store or HTTP access.
package pods

import (
	"fmt"
	"sort"
	"strconv"

	"github.com/jxdn/gpucloud-api/api"
)

// Reasons an offer can't be used (api.GPUOffer.UnavailableReason).
const (
	ReasonNoStorageClass = "no StorageClass"
	ReasonReinstall      = "agent needs re-install"
)

// shareNum/shareDen is the share of a node's CPU and memory pods may get:
// the rest is left for the system and daemon sets.
const shareNum, shareDen = 9, 10

const mib = 1 << 20

// Cluster is one cluster as offers and placement need it: its latest pod
// inventory and the admin's pod settings.
type Cluster struct {
	ID             string
	Name           string
	Connected      bool
	PodsSupported  bool
	Nodes          []api.NodeInventory
	StorageClasses []api.StorageClassInfo
	Settings       api.ClusterPodSettings
}

// Waiting is a pod of this hub that holds no GPU yet but will take one: desired
// running, not being deleted, not scheduled. Offers subtract them from the
// free GPUs of their cluster and product.
type Waiting struct {
	ClusterID  string
	GPUProduct string
	GPUs       int
}

// groupKey is one offer: the GPUs of one product, memory and CUDA on a cluster.
type groupKey struct {
	product    string
	memMiB     int
	cudaMajor  int
	cudaMinor  int
	clusterIdx int
}

// eligible reports whether a node's GPUs can be offered (spec 13 §1.2, §5.3)
// and returns its model and variant.
func eligible(n api.NodeInventory) (api.GPUModel, string, bool) {
	if n.GPUAllocatable <= 0 || n.GPUProduct == "" {
		return "", "", false
	}
	m, variant, ok := api.ModelForProduct(n.GPUProduct)
	if !ok {
		return "", "", false
	}
	if !nodeCUDA(n).AtLeast(modelMin(m)) {
		return "", "", false
	}
	return m, variant, true
}

func nodeCUDA(n api.NodeInventory) api.CUDAVersion {
	return api.CUDAVersion{Major: n.CUDAMajor, Minor: n.CUDAMinor}
}

func modelMin(m api.GPUModel) api.CUDAVersion {
	maj, min := api.ModelMinCUDA(m)
	return api.CUDAVersion{Major: maj, Minor: min}
}

// cpuShare and memShare are one GPU's share of a node: ⌊0.9 × allocatable ÷
// GPUs⌋, memory rounded down to MiB.
func cpuShare(n api.NodeInventory) int64 {
	return n.CPUAllocatableMilli * shareNum / shareDen / int64(n.GPUAllocatable)
}

func memShare(n api.NodeInventory) int64 {
	return n.MemoryAllocatableBytes / shareDen * shareNum / int64(n.GPUAllocatable) / mib * mib
}

// storage returns the StorageClass pod disks use on c (the setting, else the
// default class) and whether it is node-local; "" if there is none.
func storage(c Cluster) (name string, nodeLocal bool) {
	if c.Settings.StorageClass != "" {
		for _, sc := range c.StorageClasses {
			if sc.Name == c.Settings.StorageClass {
				return sc.Name, sc.NodeLocal
			}
		}
		return c.Settings.StorageClass, false
	}
	for _, sc := range c.StorageClasses {
		if sc.Default {
			return sc.Name, sc.NodeLocal
		}
	}
	return "", false
}

func maxDisk(s api.ClusterPodSettings) int {
	if s.MaxDiskGiB > 0 {
		return s.MaxDiskGiB
	}
	return api.DefaultPodMaxDiskGiB
}

// Offers computes the GPU offers (spec 13 §5.3) of the connected clusters,
// filtered and sorted by q. Clusters whose agent doesn't support pods but
// reports GPU nodes give their offers with ReasonReinstall.
func Offers(clusters []Cluster, waiting []Waiting, q api.OfferQuery) []api.GPUOffer {
	type group struct {
		offer api.GPUOffer
		nodes []api.NodeInventory
	}
	groups := map[groupKey]*group{}
	var keys []groupKey
	for ci, c := range clusters {
		if !c.Connected {
			continue
		}
		nodes := append([]api.NodeInventory(nil), c.Nodes...)
		sort.Slice(nodes, func(i, j int) bool { return nodes[i].Name < nodes[j].Name })
		for _, n := range nodes {
			if !n.Ready || n.Unschedulable {
				continue
			}
			m, variant, ok := eligible(n)
			if !ok {
				continue
			}
			k := groupKey{n.GPUProduct, n.GPUMemoryMiB, n.CUDAMajor, n.CUDAMinor, ci}
			g := groups[k]
			if g == nil {
				sc, local := storage(c)
				g = &group{offer: api.GPUOffer{
					ClusterID: c.ID, ClusterName: c.Name, Model: m, Variant: variant, GPUProduct: n.GPUProduct,
					GPUMemoryMiB: n.GPUMemoryMiB, CUDA: nodeCUDA(n).String(), CUDAMajor: n.CUDAMajor, CUDAMinor: n.CUDAMinor,
					DriverVersion: n.DriverVersion, MaxDiskGiB: maxDisk(c.Settings), StorageClass: sc, DiskNodeLocal: local,
				}}
				switch {
				case !c.PodsSupported:
					g.offer.UnavailableReason = ReasonReinstall
				case sc == "":
					g.offer.UnavailableReason = ReasonNoStorageClass
				}
				groups[k] = g
				keys = append(keys, k)
			}
			g.nodes = append(g.nodes, n)
		}
	}

	out := make([]api.GPUOffer, 0, len(keys))
	for _, k := range keys {
		g := groups[k]
		o := g.offer
		free := 0
		for i, n := range g.nodes {
			nodeFree := max(0, n.GPUAllocatable-n.GPUAllocated)
			o.GPUTotal += n.GPUAllocatable
			free += nodeFree
			o.MaxGPUsPerPod = max(o.MaxGPUsPerPod, nodeFree)
			cpu, mem := cpuShare(n), memShare(n)
			if i == 0 || cpu < o.CPUPerGPUMilli {
				o.CPUPerGPUMilli = cpu
			}
			if i == 0 || mem < o.MemoryPerGPUBytes {
				o.MemoryPerGPUBytes = mem
			}
			if n.SharingStrategy != "" && n.SharingStrategy != "none" {
				o.Shared = true
			}
		}
		for _, w := range waiting {
			if w.ClusterID == o.ClusterID && w.GPUProduct == o.GPUProduct {
				free -= w.GPUs
			}
		}
		o.GPUFree = max(0, free)
		o.Nodes = len(g.nodes)
		if matches(o, q) {
			out = append(out, o)
		}
	}
	sortOffers(out, q.Sort)
	return out
}

func matches(o api.GPUOffer, q api.OfferQuery) bool {
	switch {
	case q.Model != "" && o.Model != q.Model:
		return false
	case q.ClusterID != "" && o.ClusterID != q.ClusterID:
		return false
	case q.GPUs > 0 && o.MaxGPUsPerPod < q.GPUs:
		return false
	case q.VRAMMinMiB > 0 && o.GPUMemoryMiB < q.VRAMMinMiB:
		return false
	case !q.CUDAMin.IsZero() && !(api.CUDAVersion{Major: o.CUDAMajor, Minor: o.CUDAMinor}).AtLeast(q.CUDAMin):
		return false
	case q.DiskMinGiB > 0 && o.MaxDiskGiB < q.DiskMinGiB:
		return false
	}
	return true
}

// sortOffers sorts by the chosen key (free GPUs by default, GPU memory, or
// CUDA, each descending), then cluster name, product, memory and CUDA.
func sortOffers(out []api.GPUOffer, by string) {
	sort.SliceStable(out, func(i, j int) bool {
		a, b := out[i], out[j]
		ca, cb := api.CUDAVersion{Major: a.CUDAMajor, Minor: a.CUDAMinor}, api.CUDAVersion{Major: b.CUDAMajor, Minor: b.CUDAMinor}
		switch by {
		case api.OfferSortVRAM:
			if a.GPUMemoryMiB != b.GPUMemoryMiB {
				return a.GPUMemoryMiB > b.GPUMemoryMiB
			}
		case api.OfferSortCUDA:
			if ca != cb {
				return ca.AtLeast(cb)
			}
		default:
			if a.GPUFree != b.GPUFree {
				return a.GPUFree > b.GPUFree
			}
		}
		if a.ClusterName != b.ClusterName {
			return a.ClusterName < b.ClusterName
		}
		if a.GPUProduct != b.GPUProduct {
			return a.GPUProduct < b.GPUProduct
		}
		if a.GPUMemoryMiB != b.GPUMemoryMiB {
			return a.GPUMemoryMiB > b.GPUMemoryMiB
		}
		return ca != cb && ca.AtLeast(cb)
	})
}

// Placement is what a new pod gets on a cluster.
type Placement struct {
	Model        api.GPUModel
	CPU          string // quantity: per-GPU share × GPUs
	Memory       string
	StorageClass string
}

// Place checks that a pod of gpus GPUs of product, from template tpl, with
// a diskGiB disk fits cluster c (spec 13 §5.5 create checks), and returns
// its CPU and memory. The cluster may be disconnected (the pod then waits);
// its last inventory counts. Nodes that are not Ready or are cordoned
// count too: the pod queues for them. A misfit is an *api.ValidationError.
func Place(c Cluster, product string, tpl api.PodTemplate, gpus, diskGiB int) (Placement, error) {
	fail := func(field, format string, args ...any) (Placement, error) {
		return Placement{}, &api.ValidationError{Fields: []api.FieldError{{Field: field, Message: fmt.Sprintf(format, args...)}}}
	}
	if !c.PodsSupported {
		return fail("clusterId", "cluster %s can't run GPU pods yet: its agent needs re-install", c.Name)
	}
	m, _, ok := api.ModelForProduct(product)
	if !ok {
		return fail("gpuProduct", "must be the GPU product of an offer (A40, H100, H200, B200, RTXA6000, RTX6000Ada or RTXPRO6000)")
	}
	need := modelMin(m)
	if tpl.MinCUDA.AtLeast(need) {
		need = tpl.MinCUDA
	}
	var (
		found, cudaOK bool
		best          api.CUDAVersion
		fit           []api.NodeInventory
	)
	for _, n := range c.Nodes {
		if n.GPUProduct != product || n.GPUAllocatable <= 0 {
			continue
		}
		found = true
		if v := nodeCUDA(n); v.AtLeast(best) {
			best = v
		}
		if !nodeCUDA(n).AtLeast(need) {
			continue
		}
		cudaOK = true
		if tpl.MinVRAMMiB > 0 && n.GPUMemoryMiB < tpl.MinVRAMMiB {
			continue
		}
		fit = append(fit, n)
	}
	switch {
	case !found:
		return fail("gpuProduct", "cluster %s has no %s GPUs", c.Name, product)
	case !cudaOK:
		return fail("gpuProduct", "the drivers of cluster %s's %s nodes support CUDA up to %s; template %s needs %s",
			c.Name, product, best, tpl.ID, need)
	case len(fit) == 0:
		return fail("gpuProduct", "template %s needs GPUs with at least %d MiB of memory", tpl.ID, tpl.MinVRAMMiB)
	}
	most := 0
	var cpu, mem int64
	for i, n := range fit {
		most = max(most, n.GPUAllocatable)
		nodeCPU, nodeMem := cpuShare(n), memShare(n)
		if i == 0 || nodeCPU < cpu {
			cpu = nodeCPU
		}
		if i == 0 || nodeMem < mem {
			mem = nodeMem
		}
	}
	if gpus > most {
		return fail("gpus", "no node has %d GPUs (the most on one node is %d)", gpus, most)
	}
	if limit := maxDisk(c.Settings); diskGiB > limit {
		return fail("diskGiB", "at most %d GiB on cluster %s", limit, c.Name)
	}
	sc, _ := storage(c)
	if sc == "" {
		return fail("clusterId", "cluster has no StorageClass for pod disks")
	}
	if cpu <= 0 || mem <= 0 {
		return fail("gpuProduct", "cluster %s reports no CPU or memory for its %s nodes", c.Name, product)
	}
	return Placement{
		Model: m, CPU: FormatCPU(cpu * int64(gpus)), Memory: FormatMemory(mem * int64(gpus)), StorageClass: sc,
	}, nil
}

// FormatCPU writes milli-CPUs as a Kubernetes quantity: whole cores ("16")
// when exact, else millicores ("15500m").
func FormatCPU(milli int64) string {
	if milli%1000 == 0 {
		return strconv.FormatInt(milli/1000, 10)
	}
	return strconv.FormatInt(milli, 10) + "m"
}

// FormatMemory writes bytes (a whole number of MiB) as a Kubernetes
// quantity: "64Gi" when exact, else "65000Mi".
func FormatMemory(b int64) string {
	if b%(1<<30) == 0 {
		return strconv.FormatInt(b>>30, 10) + "Gi"
	}
	return strconv.FormatInt(b/mib, 10) + "Mi"
}

// ParseMemory reads a quantity FormatMemory wrote ("64Gi", "65000Mi") back
// into bytes.
func ParseMemory(q string) (int64, bool) {
	if len(q) < 3 {
		return 0, false
	}
	n, err := strconv.ParseInt(q[:len(q)-2], 10, 64)
	if err != nil || n < 0 {
		return 0, false
	}
	switch q[len(q)-2:] {
	case "Gi":
		return n << 30, true
	case "Mi":
		return n * mib, true
	}
	return 0, false
}
