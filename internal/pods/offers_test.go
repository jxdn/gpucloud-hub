package pods

import (
	"errors"
	"testing"

	"github.com/jxdn/gpucloud-api/api"
	"github.com/stretchr/testify/require"
)

// gpuNode is a Ready node with n GPUs of product on CUDA 12.8, 64 cores and
// 512 GiB.
func gpuNode(name, product string, n, allocated int) api.NodeInventory {
	return api.NodeInventory{
		Name: name, Ready: true, GPUProduct: product, GPUMemoryMiB: 81559, CUDAMajor: 12, CUDAMinor: 8,
		DriverVersion: "570.1", GPUAllocatable: n, GPUAllocated: allocated,
		CPUAllocatableMilli: 64000, MemoryAllocatableBytes: 512 << 30,
	}
}

func cluster(id, name string, nodes ...api.NodeInventory) Cluster {
	return Cluster{
		ID: id, Name: name, Connected: true, PodsSupported: true, Nodes: nodes,
		StorageClasses: []api.StorageClassInfo{{Name: "local-path", Default: true, NodeLocal: true}},
	}
}

const h100 = "NVIDIA-H100-80GB-HBM3"

func TestOffersModelFilterAndCUDA(t *testing.T) {
	old := gpuNode("old", "NVIDIA-B200", 8, 0) // B200 needs CUDA 12.8
	old.CUDAMinor = 4
	notReady := gpuNode("down", h100, 8, 0)
	notReady.Ready = false
	cordoned := gpuNode("cordoned", h100, 8, 0)
	cordoned.Unschedulable = true
	c := cluster("c-aaaaaaaaaa", "edge-1",
		gpuNode("rtx", "NVIDIA-RTX-A4000", 4, 0),
		gpuNode("gh", "NVIDIA-GH200-480GB", 1, 0),
		gpuNode("mig", "NVIDIA-A100-SXM4-40GB-MIG-1g.5gb", 7, 0),
		gpuNode("nogpu", "", 0, 0),
		old, notReady, cordoned,
		gpuNode("a40", "NVIDIA-A40", 2, 0),
	)
	got := Offers([]Cluster{c}, nil, api.OfferQuery{})
	require.Len(t, got, 1)
	require.Equal(t, api.GPUModelA40, got[0].Model)
	require.Equal(t, "NVIDIA-A40", got[0].GPUProduct)
	require.Equal(t, "12.8", got[0].CUDA)
	require.Equal(t, "570.1", got[0].DriverVersion)
}

func TestOffersFreeSharesAndWaiting(t *testing.T) {
	small := gpuNode("n2", h100, 4, 0)
	small.CPUAllocatableMilli = 20000 // 4500m per GPU
	small.MemoryAllocatableBytes = 100 << 30
	c := cluster("c-aaaaaaaaaa", "edge-1", gpuNode("n1", h100, 8, 6), small)
	waiting := []Waiting{
		{ClusterID: "c-aaaaaaaaaa", GPUProduct: h100, GPUs: 3},
		{ClusterID: "c-bbbbbbbbbb", GPUProduct: h100, GPUs: 3}, // another cluster
		{ClusterID: "c-aaaaaaaaaa", GPUProduct: "NVIDIA-A40", GPUs: 3},
	}
	got := Offers([]Cluster{c}, waiting, api.OfferQuery{})
	require.Len(t, got, 1)
	o := got[0]
	require.Equal(t, 12, o.GPUTotal)
	require.Equal(t, 2+4-3, o.GPUFree)
	require.Equal(t, 4, o.MaxGPUsPerPod, "per node, without the waiting pods")
	require.Equal(t, 2, o.Nodes)
	require.EqualValues(t, 4500, o.CPUPerGPUMilli)                // min(⌊0.9×64000/8⌋=7200, ⌊0.9×20000/4⌋=4500)
	require.EqualValues(t, int64(23040)<<20, o.MemoryPerGPUBytes) // ⌊0.9 × 100 GiB / 4⌋ = 23040 MiB
	require.Equal(t, "80GB HBM3", o.Variant)
	require.Equal(t, "local-path", o.StorageClass)
	require.True(t, o.DiskNodeLocal)
	require.Equal(t, api.DefaultPodMaxDiskGiB, o.MaxDiskGiB)
	require.Empty(t, o.UnavailableReason)
	require.False(t, o.Shared)

	// More waiting than free clamps at 0; over-allocated nodes count 0.
	got = Offers([]Cluster{c}, []Waiting{{ClusterID: "c-aaaaaaaaaa", GPUProduct: h100, GPUs: 50}}, api.OfferQuery{})
	require.Zero(t, got[0].GPUFree)
	over := cluster("c-aaaaaaaaaa", "edge-1", gpuNode("n1", h100, 2, 5))
	require.Zero(t, Offers([]Cluster{over}, nil, api.OfferQuery{})[0].GPUFree)
}

func TestOffersGroupsSharingStorageAndReasons(t *testing.T) {
	ts := gpuNode("ts", "NVIDIA-A40-SHARED", 8, 0)
	ts.SharingStrategy = "time-slicing"
	newer := gpuNode("n3", h100, 8, 0)
	newer.CUDAMinor = 9
	c := cluster("c-aaaaaaaaaa", "edge-1", gpuNode("n1", h100, 8, 0), gpuNode("n2", h100, 8, 0), newer, ts)
	got := Offers([]Cluster{c}, nil, api.OfferQuery{})
	require.Len(t, got, 3, "same product, different CUDA: separate offers")
	require.Equal(t, 16, got[0].GPUFree)
	var shared bool
	for _, o := range got {
		shared = shared || o.Shared
	}
	require.True(t, shared)

	// No StorageClass at all; a setting overrides the default.
	noSC := cluster("c-aaaaaaaaaa", "edge-1", gpuNode("n1", h100, 8, 0))
	noSC.StorageClasses = nil
	require.Equal(t, ReasonNoStorageClass, Offers([]Cluster{noSC}, nil, api.OfferQuery{})[0].UnavailableReason)
	set := c
	set.Settings = api.ClusterPodSettings{StorageClass: "ceph", MaxDiskGiB: 500}
	o := Offers([]Cluster{set}, nil, api.OfferQuery{})[0]
	require.Equal(t, "ceph", o.StorageClass)
	require.False(t, o.DiskNodeLocal)
	require.Equal(t, 500, o.MaxDiskGiB)

	// An agent without pod support; a disconnected cluster is skipped.
	old := c
	old.PodsSupported = false
	require.Equal(t, ReasonReinstall, Offers([]Cluster{old}, nil, api.OfferQuery{})[0].UnavailableReason)
	gone := c
	gone.Connected = false
	require.Empty(t, Offers([]Cluster{gone}, nil, api.OfferQuery{}))
}

func TestOffersQueryAndSort(t *testing.T) {
	a40 := gpuNode("a", "NVIDIA-A40", 4, 0)
	a40.GPUMemoryMiB = 46068
	a40.CUDAMinor = 4
	b200 := gpuNode("b", "NVIDIA-B200", 2, 0)
	b200.GPUMemoryMiB = 183359
	b200.CUDAMinor = 10
	c1 := cluster("c-aaaaaaaaaa", "zeta", a40, gpuNode("h", h100, 8, 2))
	c2 := cluster("c-bbbbbbbbbb", "alpha", b200, gpuNode("h2", h100, 6, 0))
	c2.Settings.MaxDiskGiB = 1000
	all := []Cluster{c1, c2}

	products := func(q api.OfferQuery) []string {
		var out []string
		for _, o := range Offers(all, nil, q) {
			out = append(out, o.ClusterName+"/"+o.GPUProduct)
		}
		return out
	}
	// Free desc, then cluster name.
	require.Equal(t, []string{"alpha/" + h100, "zeta/" + h100, "zeta/NVIDIA-A40", "alpha/NVIDIA-B200"}, products(api.OfferQuery{}))
	require.Equal(t, []string{"alpha/NVIDIA-B200", "alpha/" + h100, "zeta/" + h100, "zeta/NVIDIA-A40"}, products(api.OfferQuery{Sort: api.OfferSortVRAM}))
	require.Equal(t, []string{"alpha/NVIDIA-B200", "alpha/" + h100, "zeta/" + h100, "zeta/NVIDIA-A40"}, products(api.OfferQuery{Sort: api.OfferSortCUDA}),
		"12.10 is newer than 12.8")

	require.Equal(t, []string{"zeta/NVIDIA-A40"}, products(api.OfferQuery{Model: api.GPUModelA40}))
	require.Equal(t, []string{"alpha/" + h100, "alpha/NVIDIA-B200"}, products(api.OfferQuery{ClusterID: "c-bbbbbbbbbb"}))
	require.Equal(t, []string{"alpha/" + h100, "zeta/" + h100}, products(api.OfferQuery{GPUs: 5}))
	require.Equal(t, []string{"alpha/NVIDIA-B200"}, products(api.OfferQuery{VRAMMinMiB: 100000}))
	require.Equal(t, []string{"alpha/" + h100, "zeta/" + h100, "alpha/NVIDIA-B200"}, products(api.OfferQuery{CUDAMin: api.CUDAVersion{Major: 12, Minor: 5}}))
	require.Equal(t, []string{"alpha/" + h100, "alpha/NVIDIA-B200"}, products(api.OfferQuery{DiskMinGiB: 300}))
}

func TestPlace(t *testing.T) {
	tpl := api.PodTemplate{ID: "pytorch", MinCUDA: api.CUDAVersion{Major: 12, Minor: 8}}
	c := cluster("c-aaaaaaaaaa", "edge-1", gpuNode("n1", h100, 8, 8), gpuNode("n2", h100, 4, 0))
	p, err := Place(c, h100, tpl, 8, 100)
	require.NoError(t, err, "allocated GPUs don't matter: the pod queues")
	require.Equal(t, api.GPUModelH100, p.Model)
	require.Equal(t, "57600m", p.CPU)      // ⌊0.9×64000/8⌋ = 7200 × 8
	require.Equal(t, "471856Mi", p.Memory) // ⌊0.9 × 512 GiB / 8⌋ = 58982 MiB × 8
	require.Equal(t, "local-path", p.StorageClass)

	field := func(err error) string {
		var verr *api.ValidationError
		require.True(t, errors.As(err, &verr), "%v", err)
		return verr.Fields[0].Field + ": " + verr.Fields[0].Message
	}
	_, err = Place(c, h100, tpl, 9, 100)
	require.Equal(t, "gpus: no node has 9 GPUs (the most on one node is 8)", field(err))
	_, err = Place(c, "NVIDIA-A40", tpl, 1, 100)
	require.Equal(t, "gpuProduct: cluster edge-1 has no NVIDIA-A40 GPUs", field(err))
	_, err = Place(c, h100, tpl, 1, 300)
	require.Equal(t, "diskGiB: at most 200 GiB on cluster edge-1", field(err))
	_, err = Place(c, h100, api.PodTemplate{ID: "big", MinCUDA: api.CUDAVersion{Major: 13}}, 1, 20)
	require.Contains(t, field(err), "support CUDA up to 12.8; template big needs 13.0")
	_, err = Place(c, h100, api.PodTemplate{ID: "big", MinVRAMMiB: 200000}, 1, 20)
	require.Contains(t, field(err), "at least 200000 MiB")

	noSC := c
	noSC.StorageClasses = nil
	_, err = Place(noSC, h100, tpl, 1, 20)
	require.Equal(t, "clusterId: cluster has no StorageClass for pod disks", field(err))
	old := c
	old.PodsSupported = false
	_, err = Place(old, h100, tpl, 1, 20)
	require.Contains(t, field(err), "needs re-install")
}

func TestQuantities(t *testing.T) {
	require.Equal(t, "16", FormatCPU(16000))
	require.Equal(t, "15500m", FormatCPU(15500))
	require.Equal(t, "64Gi", FormatMemory(64<<30))
	require.Equal(t, "65000Mi", FormatMemory(65000<<20))
	for _, q := range []string{"64Gi", "65000Mi"} {
		b, ok := ParseMemory(q)
		require.True(t, ok)
		require.Equal(t, q, FormatMemory(b))
	}
	for _, q := range []string{"", "Gi", "1G", "-1Mi", "x Mi"} {
		_, ok := ParseMemory(q)
		require.False(t, ok, q)
	}
}
