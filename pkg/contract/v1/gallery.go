package contract

const CmdGalleryContext = "gallery.context"
const CapGalleryExec = "gallery.exec"

type GalleryServer struct {
	ClientID    string   `json:"client_id,omitempty"` // current supported activation only, not an authorization token
	Detached    bool     `json:"detached,omitempty"`
	ServerID    string   `json:"server_id"`
	DisplayName string   `json:"display_name"`
	Gallery     string   `json:"gallery"`
	Reader      []string `json:"reader"`
	Index       []string `json:"index"`
}

type GalleryContextResult struct {
	Exec    string          `json:"exec,omitempty"` // local daemon executable, never supplied by the server
	Servers []GalleryServer `json:"servers"`
}
