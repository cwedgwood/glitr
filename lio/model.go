package lio

import "net/netip"

// The object model mirrors the kernel's LIO configfs hierarchy. Each struct
// holds only what describes kernel state.

// DefaultPortalPort is the standard iSCSI portal port.
const DefaultPortalPort = 3260

// BackstoreType enumerates supported core backstore plugins.
type BackstoreType string

const (
	// FileIO is the fileio backstore plugin (file-backed).
	FileIO BackstoreType = "fileio"
	// IBlock is the iblock backstore plugin (block-device-backed).
	IBlock BackstoreType = "iblock"
)

// Backstore is a core storage object, core/<plugin>_<hba>/<name>. Its backing
// file or device must already exist.
type Backstore struct {
	Type BackstoreType `json:"type"`
	// HBA is the host bus adapter index of the directory core/<plugin>_<HBA>,
	// and part of a backstore's identity: the same name under two HBAs is two
	// objects. Several backstores may share one.
	HBA int `json:"hba"`
	// Name is the storage object name (directory under the HBA).
	Name string `json:"name"`
	// Dev is the backing file (fileio) or block device (iblock) path.
	Dev string `json:"dev"`
	// BufferedIO opens the backing file of a fileio backstore without O_DSYNC,
	// so that writes are acknowledged from the page cache, before they are on
	// stable storage. It is fixed when the object is created, and only
	// replacing the backstore changes it.
	//
	// The kernel then sets attrib/emulate_write_cache to 1, but lets it be set
	// back to 0 later: MEASURED on Azure Linux 3.0, kernel 6.6.144.1. Such a
	// device loses acknowledged writes at a power cut, and its initiators can't
	// know to flush them. The info line keeps showing the real mode, as it
	// doesn't come from the attribute (linux v6.6
	// drivers/target/target_core_file.c, fd_show_configfs_dev_params), so a
	// pass corrects the attribute by it.
	BufferedIO bool `json:"buffered_io,omitempty"`

	// Size is the device size in bytes. For fileio, if zero the size of
	// the existing backing file is used.
	Size int64 `json:"size,omitempty"`
	// WWN is the T10 vpd_unit_serial written to wwn/vpd_unit_serial — the
	// device's stable serial, NOT the initiator-visible NAA WWID (which the
	// kernel derives from it: 0x6001405<wwn> zero-padded, and is read-only).
	// It must be 16 lowercase hex digits (the width that fits LIO's NAA
	// designator) and unique among backstores: initiators take devices with
	// equal serials, or none, for paths to one device. Discovery reports the
	// live value without its "T10 ... :" prefix, empty if it was never set.
	WWN string `json:"wwn,omitempty"`
	// VendorID, ProductID and Revision are the SCSI inquiry identity
	// strings (wwn/vendor_id, wwn/product_id, wwn/revision). Empty means
	// leave the kernel default. Like WWN they are immutable once the
	// backstore is exported (LUN-mapped), so they are set before mapping.
	VendorID  string `json:"vendor_id,omitempty"`
	ProductID string `json:"product_id,omitempty"`
	Revision  string `json:"revision,omitempty"`
	// Attributes are the attrib/* values to enforce, such as block_size. Only
	// listed keys are managed. They are written after the backstore is enabled,
	// which resets block_size, and before it is exported, after which some
	// can't change.
	//
	// Set force_pr_aptpl to 1 for a device whose reservations must survive a
	// restart. Otherwise one REGISTER without the APTPL bit, from any
	// initiator, erases the saved reservation and registrations of all of them,
	// and a fenced initiator can write after the restart (linux v6.6
	// drivers/target/target_core_pr.c, core_scsi3_update_and_write_aptpl).
	Attributes map[string]string `json:"attributes,omitempty"`
}

// Portal is a TPG network portal (np/<ip>:<port>).
type Portal struct {
	// IP is the bind address. It must not have a zone.
	IP netip.Addr `json:"ip"`
	// Port is the TCP port. Zero means DefaultPortalPort.
	Port uint16 `json:"port,omitempty"`
}

// LUN is a TPG logical unit (lun/lun_<index>) mapping to a backstore.
type LUN struct {
	Index int `json:"index"`
	// Backstore is the name of the Backstore this LUN exposes.
	Backstore string `json:"backstore"`
}

// MappedLUN maps a TPG LUN into an ACL (acls/<iqn>/lun_<index>).
//
// If an ACL maps one backstore twice, removing either mapping ends the SCSI-3
// registrations made through both, and a reservation held through either, except
// that an All Registrants one passes to another registrant, if there is one (linux
// v6.6 drivers/target/target_core_pr.c, core_scsi3_free_pr_reg_from_nacl and
// __core_scsi3_complete_pro_release).
type MappedLUN struct {
	Index        int  `json:"index"`                   // mapped LUN number seen by the initiator
	TPGLUN       int  `json:"tpg_lun"`                 // the TPG LUN index it points at
	WriteProtect bool `json:"write_protect,omitempty"` // read-only export when true
}

// ACL is an initiator node ACL (acls/<initiator-iqn>).
type ACL struct {
	InitiatorIQN string      `json:"initiator_iqn"`
	MappedLUNs   []MappedLUN `json:"mapped_luns,omitempty"`
}

// TPG is an iSCSI target portal group (tpgt_<tag>).
type TPG struct {
	Tag     int      `json:"tag"`
	Enable  bool     `json:"enable"`
	Portals []Portal `json:"portals,omitempty"`
	LUNs    []LUN    `json:"luns,omitempty"`
	ACLs    []ACL    `json:"acls,omitempty"`
	// Attributes are attrib/* values to enforce (e.g. authentication,
	// generate_node_acls). Only listed keys are managed.
	Attributes map[string]string `json:"attributes,omitempty"`
}

// Target is an iSCSI target (iscsi/<iqn>).
type Target struct {
	IQN  string `json:"iqn"`
	TPGs []TPG  `json:"tpgs,omitempty"`
}

// Config is a complete desired-state description spanning backstores
// and iSCSI targets.
type Config struct {
	Backstores []Backstore `json:"backstores,omitempty"`
	Targets    []Target    `json:"targets,omitempty"`
}

func (p Portal) port() uint16 {
	if p.Port == 0 {
		return DefaultPortalPort
	}
	return p.Port
}

// dirName is the plugin_HBA directory for a backstore, e.g. "fileio_0".
func (b Backstore) dirName() string {
	return string(b.Type) + "_" + itoa(b.HBA)
}
