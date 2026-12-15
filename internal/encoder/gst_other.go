//go:build !linux

package encoder

type gstPipeline struct{}

func startGst(string) (*gstPipeline, error)               { return nil, errNoGst }
func (p *gstPipeline) wait() error                        { return errNoGst }
func (p *gstPipeline) setEncoderUint(string, uint32) bool { return false }
func (p *gstPipeline) forceKeyframe() bool                { return false }
func (p *gstPipeline) stop()                              {}
