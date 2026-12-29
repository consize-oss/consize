module example.com/consize-plugin-sdk-fixture

go 1.26.0

require github.com/consize-oss/consize v0.0.0

require k8s.io/apimachinery v0.37.1 // indirect

replace github.com/consize-oss/consize => ../..
