package server

// capacityTotal is zero unless the active router uses the capacity planner.
// The planner itself is unitless; the private UI presents its values as GB.
func (s *Server) capacityTotal() int {
	if s.cfg.Routing.Router.Use != "matrix" {
		return 0
	}
	matrix := s.cfg.Routing.Router.Settings.Matrix
	if !matrix.CapacityMode() {
		return 0
	}
	return matrix.Capacity
}

func (s *Server) metalCapacity() (float64, map[string]float64, map[string]float64) {
	if local, ok := s.local.(interface {
		MetalCapacity() (float64, map[string]float64, map[string]float64)
	}); ok {
		return local.MetalCapacity()
	}
	return 0, nil, nil
}
