package contract

const CmdGalleryContext = "gallery.context"

type GalleryServer struct {
	ServerID    string   `json:"server_id"`
	DisplayName string   `json:"display_name"`
	Gallery     string   `json:"gallery"`
	Reader      []string `json:"reader"`
	Index       []string `json:"index"`
}

type GalleryContextResult struct {
	Servers []GalleryServer `json:"servers"`
}
