package tgt

import "context"

// NvmfCreateTransportParams are nvmf_create_transport's params, the ones dnv
// sets.
type NvmfCreateTransportParams struct {
	Trtype              string  `json:"trtype"`
	MaxQueueDepth       uint16  `json:"max_queue_depth,omitempty"`
	MaxIoQpairsPerCtrlr uint16  `json:"max_io_qpairs_per_ctrlr,omitempty"`
	InCapsuleDataSize   *uint32 `json:"in_capsule_data_size,omitempty"`
	MaxIoSize           uint32  `json:"max_io_size,omitempty"`
	MaxAqDepth          uint32  `json:"max_aq_depth,omitempty"`
	Zcopy               bool    `json:"zcopy,omitempty"`
	C2hSuccess          *bool   `json:"c2h_success,omitempty"`
	SockPriority        uint32  `json:"sock_priority,omitempty"`
	AbortTimeoutSec     uint32  `json:"abort_timeout_sec,omitempty"`
	AckTimeout          uint32  `json:"ack_timeout,omitempty"`
}

// NvmfCreateTransport makes the NVMe-oF target's transport.
func (c *Client) NvmfCreateTransport(ctx context.Context, p NvmfCreateTransportParams) error {
	return c.Call(ctx, MethodNvmfCreateTransport, p, nil)
}

// NvmfTransport is one entry of nvmf_get_transports.
type NvmfTransport struct {
	Trtype              string `json:"trtype"`
	MaxQueueDepth       uint32 `json:"max_queue_depth"`
	MaxIoQpairsPerCtrlr uint32 `json:"max_io_qpairs_per_ctrlr"`
	InCapsuleDataSize   uint32 `json:"in_capsule_data_size"`
	MaxIoSize           uint32 `json:"max_io_size"`
	MaxAqDepth          uint32 `json:"max_aq_depth"`
	Zcopy               bool   `json:"zcopy"`
	C2hSuccess          bool   `json:"c2h_success"`
	SockPriority        uint32 `json:"sock_priority"`
	AbortTimeoutSec     uint32 `json:"abort_timeout_sec"`
	AckTimeout          uint32 `json:"ack_timeout"`
}

// NvmfGetTransports lists the transports, or those of one trtype.
func (c *Client) NvmfGetTransports(ctx context.Context, trtype string) ([]NvmfTransport, error) {
	var out []NvmfTransport
	var p any
	if trtype != "" {
		p = struct {
			Trtype string `json:"trtype"`
		}{trtype}
	}
	if err := c.Call(ctx, MethodNvmfGetTransports, p, &out); err != nil {
		return nil, err
	}
	return out, nil
}

// NvmfCreateSubsystemParams are nvmf_create_subsystem's params.
type NvmfCreateSubsystemParams struct {
	NQN           string `json:"nqn"`
	SerialNumber  string `json:"serial_number,omitempty"`
	ModelNumber   string `json:"model_number,omitempty"`
	MaxNamespaces uint32 `json:"max_namespaces,omitempty"`
	AllowAnyHost  bool   `json:"allow_any_host,omitempty"`
	AnaReporting  bool   `json:"ana_reporting,omitempty"`
	MinCntlid     uint16 `json:"min_cntlid,omitempty"`
	MaxCntlid     uint16 `json:"max_cntlid,omitempty"`
}

// NvmfCreateSubsystem makes a subsystem; it starts with no namespace, no
// listener and no host.
func (c *Client) NvmfCreateSubsystem(ctx context.Context, p NvmfCreateSubsystemParams) error {
	return c.Call(ctx, MethodNvmfCreateSubsystem, p, nil)
}

// nqnParams are the params of the methods that take only an NQN.
type nqnParams struct {
	NQN string `json:"nqn"`
}

// NvmfDeleteSubsystem deletes a subsystem; one dnv_tgt does not have is
// answered with CodeInvalidParams "... not found" (IsNotFound).
func (c *Client) NvmfDeleteSubsystem(ctx context.Context, nqn string) error {
	return c.Call(ctx, MethodNvmfDeleteSubsystem, nqnParams{nqn}, nil)
}

// ListenAddress is an NVMe-oF listen address: a listener's in params and in
// answers alike.
type ListenAddress struct {
	Trtype  string `json:"trtype"`
	Adrfam  string `json:"adrfam,omitempty"`
	Traddr  string `json:"traddr"`
	Trsvcid string `json:"trsvcid,omitempty"`
}

// NvmfHost is a host of a subsystem's allowed list.
type NvmfHost struct {
	NQN string `json:"nqn"`
}

// NvmfNamespace is a namespace of a subsystem; Anagrpid is listed when the
// subsystem reports ANA.
type NvmfNamespace struct {
	Nsid     uint32 `json:"nsid"`
	BdevName string `json:"bdev_name"`
	Name     string `json:"name,omitempty"`
	Nguid    string `json:"nguid,omitempty"`
	Eui64    string `json:"eui64,omitempty"`
	UUID     string `json:"uuid,omitempty"`
	Anagrpid uint32 `json:"anagrpid,omitempty"`
}

// NvmfSubsystem is one entry of nvmf_get_subsystems. ListenAddresses lists
// the active listeners; their ANA states are nvmf_subsystem_get_listeners',
// the connected controllers nvmf_subsystem_get_controllers'.
type NvmfSubsystem struct {
	NQN             string          `json:"nqn"`
	Subtype         string          `json:"subtype"`
	ListenAddresses []ListenAddress `json:"listen_addresses"`
	AllowAnyHost    bool            `json:"allow_any_host"`
	Hosts           []NvmfHost      `json:"hosts"`
	SerialNumber    string          `json:"serial_number,omitempty"`
	ModelNumber     string          `json:"model_number,omitempty"`
	MaxNamespaces   uint32          `json:"max_namespaces,omitempty"`
	MinCntlid       uint16          `json:"min_cntlid,omitempty"`
	MaxCntlid       uint16          `json:"max_cntlid,omitempty"`
	Namespaces      []NvmfNamespace `json:"namespaces,omitempty"`
}

// NvmfGetSubsystems lists every subsystem, or the one with nqn (CodeInvalidParams
// "... not found" when there is none).
func (c *Client) NvmfGetSubsystems(ctx context.Context, nqn string) ([]NvmfSubsystem, error) {
	var out []NvmfSubsystem
	var p any
	if nqn != "" {
		p = nqnParams{nqn}
	}
	if err := c.Call(ctx, MethodNvmfGetSubsystems, p, &out); err != nil {
		return nil, err
	}
	return out, nil
}

// GetSubsystem is the subsystem with nqn, or nil when there is none.
func (c *Client) GetSubsystem(ctx context.Context, nqn string) (*NvmfSubsystem, error) {
	return getOne(c.NvmfGetSubsystems(ctx, nqn))
}

// NvmfNamespaceParams are the namespace of nvmf_subsystem_add_ns.
type NvmfNamespaceParams struct {
	BdevName      string `json:"bdev_name"`
	Nsid          uint32 `json:"nsid,omitempty"`
	UUID          string `json:"uuid,omitempty"`
	Nguid         string `json:"nguid,omitempty"`
	Eui64         string `json:"eui64,omitempty"`
	Anagrpid      uint32 `json:"anagrpid,omitempty"`
	NoAutoVisible bool   `json:"no_auto_visible,omitempty"`
}

// NvmfSubsystemAddNsParams are nvmf_subsystem_add_ns' params.
type NvmfSubsystemAddNsParams struct {
	NQN       string              `json:"nqn"`
	Namespace NvmfNamespaceParams `json:"namespace"`
}

// NvmfSubsystemAddNs adds a namespace; it answers its nsid.
func (c *Client) NvmfSubsystemAddNs(ctx context.Context, p NvmfSubsystemAddNsParams) (uint32, error) {
	var out uint32
	err := c.Call(ctx, MethodNvmfSubsystemAddNs, p, &out)
	return out, err
}

// NvmfSubsystemRemoveNs removes namespace nsid of a subsystem.
func (c *Client) NvmfSubsystemRemoveNs(ctx context.Context, nqn string, nsid uint32) error {
	p := struct {
		NQN  string `json:"nqn"`
		Nsid uint32 `json:"nsid"`
	}{nqn, nsid}
	return c.Call(ctx, MethodNvmfSubsystemRemoveNs, p, nil)
}

// The ANA states of a listener, as the NVMe-oF RPCs spell them.
const (
	AnaOptimized      = "optimized"
	AnaNonOptimized   = "non_optimized"
	AnaInaccessible   = "inaccessible"
	AnaPersistentLoss = "persistent_loss"
	AnaChange         = "change"
)

// NvmfSubsystemAddListenerParams are nvmf_subsystem_add_listener's params.
type NvmfSubsystemAddListenerParams struct {
	NQN           string        `json:"nqn"`
	ListenAddress ListenAddress `json:"listen_address"`
	AnaState      string        `json:"ana_state,omitempty"`
	SecureChannel bool          `json:"secure_channel,omitempty"`
}

// NvmfSubsystemAddListener adds a listener to a subsystem.
func (c *Client) NvmfSubsystemAddListener(ctx context.Context,
	p NvmfSubsystemAddListenerParams) error {
	return c.Call(ctx, MethodNvmfSubsystemAddListener, p, nil)
}

// NvmfSubsystemRemoveListener removes a listener of a subsystem.
func (c *Client) NvmfSubsystemRemoveListener(ctx context.Context, nqn string,
	addr ListenAddress) error {
	p := struct {
		NQN           string        `json:"nqn"`
		ListenAddress ListenAddress `json:"listen_address"`
	}{nqn, addr}
	return c.Call(ctx, MethodNvmfSubsystemRemoveListener, p, nil)
}

// NvmfSubsystemListenerSetAnaStateParams are
// nvmf_subsystem_listener_set_ana_state's params; Anagrpid 0 sets every ANA
// group of the listener.
type NvmfSubsystemListenerSetAnaStateParams struct {
	NQN           string        `json:"nqn"`
	ListenAddress ListenAddress `json:"listen_address"`
	AnaState      string        `json:"ana_state"`
	Anagrpid      uint32        `json:"anagrpid,omitempty"`
}

// NvmfSubsystemListenerSetAnaState sets the ANA state of a listener.
func (c *Client) NvmfSubsystemListenerSetAnaState(ctx context.Context,
	p NvmfSubsystemListenerSetAnaStateParams) error {
	return c.Call(ctx, MethodNvmfSubsystemListenerSetAnaState, p, nil)
}

// NvmfAnaState is the ANA state of one ANA group at a listener.
type NvmfAnaState struct {
	AnaGroup uint32 `json:"ana_group"`
	AnaState string `json:"ana_state"`
}

// NvmfListener is one entry of nvmf_subsystem_get_listeners; AnaStates is
// listed when the subsystem reports ANA, one per ANA group.
type NvmfListener struct {
	Address   ListenAddress  `json:"address"`
	AnaStates []NvmfAnaState `json:"ana_states,omitempty"`
}

// NvmfSubsystemGetListeners lists the listeners of a subsystem.
func (c *Client) NvmfSubsystemGetListeners(ctx context.Context, nqn string) ([]NvmfListener, error) {
	var out []NvmfListener
	if err := c.Call(ctx, MethodNvmfSubsystemGetListeners, nqnParams{nqn}, &out); err != nil {
		return nil, err
	}
	return out, nil
}

// hostParams are the params of nvmf_subsystem_add_host.
type hostParams struct {
	NQN  string `json:"nqn"`
	Host string `json:"host"`
}

// NvmfSubsystemAddHost puts a host on a subsystem's allowed list.
func (c *Client) NvmfSubsystemAddHost(ctx context.Context, nqn, host string) error {
	return c.Call(ctx, MethodNvmfSubsystemAddHost, hostParams{nqn, host}, nil)
}

// NvmfSubsystemRemoveHostParams are nvmf_subsystem_remove_host's params;
// TimeoutMs 0 takes SPDK's DefaultRemoveHostMs.
type NvmfSubsystemRemoveHostParams struct {
	NQN       string `json:"nqn"`
	Host      string `json:"host"`
	TimeoutMs uint64 `json:"timeout_ms,omitempty"`
}

// NvmfSubsystemRemoveHost takes a host off a subsystem's allowed list at once
// and answers once no controller of the host remains, under
// RemoveHostTimeout(TimeoutMs). IsRemoveHostTimeout reads dnv_tgt's answer
// that the controllers were not all gone within TimeoutMs: the host is off
// the list, and the caller polls the controllers; it never confirms a fence
// on that answer. A host not on the list is answered with CodeInternalError
// too, with another text.
func (c *Client) NvmfSubsystemRemoveHost(ctx context.Context,
	p NvmfSubsystemRemoveHostParams) error {
	return c.CallTimeout(ctx, MethodNvmfSubsystemRemoveHost, p, nil,
		RemoveHostTimeout(p.TimeoutMs))
}

// NvmfController is one entry of nvmf_subsystem_get_controllers: a host's
// controller connected to the subsystem.
type NvmfController struct {
	Cntlid      uint32 `json:"cntlid"`
	Cntrltype   string `json:"cntrltype"`
	Hostnqn     string `json:"hostnqn"`
	Hostid      string `json:"hostid"`
	NumIoQpairs uint32 `json:"num_io_qpairs"`
}

// NvmfSubsystemGetControllers lists the controllers connected to a subsystem.
func (c *Client) NvmfSubsystemGetControllers(ctx context.Context, nqn string) ([]NvmfController, error) {
	var out []NvmfController
	if err := c.Call(ctx, MethodNvmfSubsystemGetControllers, nqnParams{nqn}, &out); err != nil {
		return nil, err
	}
	return out, nil
}
