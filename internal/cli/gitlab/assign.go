package gitlabcli

import "math"

// assign solves the assignment problem for a square cost matrix (Hungarian
// method) and returns the column chosen for each row.
func assign(cost [][]int) []int {
	n := len(cost)
	u, v := make([]int, n+1), make([]int, n+1)
	p, way := make([]int, n+1), make([]int, n+1)
	for i := 1; i <= n; i++ {
		p[0] = i
		j0 := 0
		minv := make([]int, n+1)
		for j := range minv {
			minv[j] = math.MaxInt
		}
		used := make([]bool, n+1)
		for {
			used[j0] = true
			j0 = relax(cost, u, v, p, way, minv, used, j0)
			if p[j0] == 0 {
				break
			}
		}
		for j0 != 0 {
			j1 := way[j0]
			p[j0] = p[j1]
			j0 = j1
		}
	}
	col := make([]int, n)
	for j := 1; j <= n; j++ {
		if p[j] > 0 {
			col[p[j]-1] = j - 1
		}
	}
	return col
}

// relax moves the potentials by the smallest slack and returns the next column.
func relax(cost [][]int, u, v, p, way, minv []int, used []bool, j0 int) int {
	i0, delta, j1 := p[j0], math.MaxInt, 0
	for j := 1; j < len(minv); j++ {
		if used[j] {
			continue
		}
		if cur := cost[i0-1][j-1] - u[i0] - v[j]; cur < minv[j] {
			minv[j], way[j] = cur, j0
		}
		if minv[j] < delta {
			delta, j1 = minv[j], j
		}
	}
	for j := range minv {
		if used[j] {
			u[p[j]] += delta
			v[j] -= delta
		} else {
			minv[j] -= delta
		}
	}
	return j1
}
